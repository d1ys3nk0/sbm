package controller

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

type diagnostics struct {
	LastCheck   *healthCheck   `json:"last_check,omitempty"`
	LastHealthy *healthyServer `json:"last_healthy,omitempty"`
	Checking    bool           `json:"check_in_progress,omitempty"`
}

type healthyServer struct {
	Server server    `json:"server"`
	At     time.Time `json:"at"`
}

type healthCheck struct {
	Trigger   string        `json:"trigger"`
	Completed time.Time     `json:"completed_at"`
	Duration  int64         `json:"duration_ms"`
	Attempts  []nodeAttempt `json:"attempts,omitempty"`
	Routes    []probeResult `json:"routes,omitempty"`
	Reason    string        `json:"reason,omitempty"`
	Blocked   bool          `json:"proxy_blocked"`
	started   time.Time
}

type nodeAttempt struct {
	Server    server        `json:"server"`
	Role      string        `json:"role"`
	Downloads []probeResult `json:"downloads,omitempty"`
}

type probeResult struct {
	Name          string `json:"name"`
	Outcome       string `json:"outcome"`
	Duration      int64  `json:"duration_ms"`
	HTTP          int    `json:"http_status,omitempty"`
	Expected      int    `json:"expected_status"`
	Bytes         *int   `json:"bytes,omitempty"`
	ExpectedBytes int    `json:"expected_bytes,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// Only numeric curl write-out fields and known failure categories may cross
// the status socket. Never forward a command, URL or raw error.
func measureProbe(ctx context.Context, name string, status, size int, start time.Time, r result) probeResult {
	p := probeResult{Name: name, Expected: status, ExpectedBytes: size, Duration: time.Since(start).Milliseconds(), Outcome: "failed"}
	fields := strings.Fields(r.stdout)
	if len(fields) > 0 {
		p.HTTP, _ = strconv.Atoi(fields[0])
	}
	if size > 0 && len(fields) == 2 {
		if n, err := strconv.Atoi(fields[1]); err == nil {
			p.Bytes = &n
		}
	}
	expected := strconv.Itoa(status)
	if size > 0 {
		expected += " " + strconv.Itoa(size)
	}
	switch {
	case ctx.Err() == context.Canceled && size > 0:
		p.Outcome = "cancelled"
	case ctx.Err() == context.Canceled:
		p.Reason = "route check cancelled"
	case ctx.Err() == context.DeadlineExceeded || r.code == 28:
		p.Reason = "timeout"
	case r.code == 6:
		p.Reason = "DNS lookup failed"
	case r.code == 7:
		p.Reason = "connection failed"
	case r.code == 35 || r.code == 60:
		p.Reason = "TLS failure"
	case p.HTTP != 0 && p.HTTP != status:
		p.Reason = fmt.Sprintf("HTTP %d, expected %d", p.HTTP, status)
	case r.code == 18 || r.code == 63 || (size > 0 && p.Bytes != nil && *p.Bytes != size):
		p.Reason = "download size mismatch"
	case r.code != 0 || p.HTTP != status:
		p.Reason = "request failed"
	case r.stdout != expected:
		p.Reason = "invalid probe response"
	default:
		p.Outcome = "passed"
	}
	return p
}

func (p probeResult) detail() string {
	if p.Outcome == "cancelled" {
		return "another provider passed"
	}
	if p.Outcome == "skipped" {
		return "previous check failed"
	}
	text := p.Reason
	if text == "" {
		text = fmt.Sprintf("HTTP %d", p.HTTP)
	}
	if p.Bytes != nil {
		text += fmt.Sprintf(", %d bytes", *p.Bytes)
		if *p.Bytes != p.ExpectedBytes {
			text += fmt.Sprintf(" (expected %d)", p.ExpectedBytes)
		}
	}
	return text
}

func (a nodeAttempt) passed() bool {
	for _, p := range a.Downloads {
		if p.Outcome == "passed" {
			return true
		}
	}
	return false
}

func (h *healthCheck) summary() string {
	var parts []string
	if n := len(h.Attempts); n > 0 {
		passed := 0
		for _, a := range h.Attempts {
			if a.passed() {
				passed++
			}
		}
		if n == 1 {
			if passed == 1 {
				parts = append(parts, "download passed")
			} else if len(h.Attempts[0].Downloads) > 0 {
				parts = append(parts, "download failed")
			} else {
				parts = append(parts, "download not run")
			}
		} else {
			parts = append(parts, fmt.Sprintf("%d servers tested, %d passed", n, passed))
		}
	}
	if len(h.Routes) > 0 {
		passed := 0
		for _, r := range h.Routes {
			if r.Outcome == "passed" {
				passed++
			}
		}
		parts = append(parts, fmt.Sprintf("routes %d/%d passed", passed, len(h.Routes)))
	}
	if len(parts) == 0 {
		return "not run"
	}
	return strings.Join(parts, ", ")
}

func printDiagnostics(out io.Writer, s statusReply, verbose bool, now time.Time) {
	age := func(t time.Time) time.Duration { return max(0, now.Sub(t).Truncate(time.Second)) }
	h := s.LastCheck
	if s.ServerStatus != nil {
		fmt.Fprintln(out, "Server selection:", s.SelectionMode)
		if s.PinnedServer != nil {
			fmt.Fprintln(out, "Pinned server:", serverName(*s.PinnedServer, verbose))
		}
		active := "unknown"
		if s.ActiveServer != nil {
			active = serverName(*s.ActiveServer, verbose)
		} else if h != nil && h.Blocked {
			active = "none (proxy traffic blocked)"
		}
		if s.Checking && h != nil {
			fmt.Fprintln(out, "Active server at last check:", active)
		} else {
			fmt.Fprintln(out, "Active server:", active)
		}
	}
	if s.Checking {
		fmt.Fprintln(out, "Health check in progress")
	}
	if h == nil {
		if s.State == "running" {
			fmt.Fprintln(out, "Last check: unavailable")
		}
		if s.ServerStatus != nil && s.SelectionIssue != "" {
			fmt.Fprintln(out, "Server issue:", s.SelectionIssue)
		}
		return
	}
	fmt.Fprintf(out, "Last check: %s ago (%d ms)\nProbes: %s\n", age(h.Completed), h.Duration, h.summary())
	if h.Reason != "" {
		fmt.Fprintln(out, "Reason:", h.Reason)
	}
	if last := s.LastHealthy; last != nil && (s.Health != "healthy" || verbose) {
		fmt.Fprintf(out, "Last healthy: %s ago (%s)\n", age(last.At), serverName(last.Server, verbose))
	}
	if !verbose {
		return
	}
	fmt.Fprintf(out, "\nLatest health check\n  Completed: %s\n  Duration: %d ms\n  Trigger: %s\n", h.Completed.Local().Format("2006-01-02 15:04:05 -0700"), h.Duration, h.Trigger)
	printProbe := func(p probeResult) {
		fmt.Fprintf(out, "    %-16s %-10s %6d ms   %s\n", p.Name, strings.ToUpper(p.Outcome), p.Duration, p.detail())
	}
	for _, a := range h.Attempts {
		fmt.Fprintf(out, "\n  %s (%s)\n", serverName(a.Server, true), a.Role)
		for _, p := range a.Downloads {
			printProbe(p)
		}
	}
	if len(h.Routes) > 0 {
		fmt.Fprintln(out, "\n  Route checks")
		for _, p := range h.Routes {
			printProbe(p)
		}
	} else if h.Reason != "" {
		fmt.Fprintln(out, "\n  Route checks: not run")
	}
	if h.Blocked {
		fmt.Fprintln(out, "\n  Result: Proxy traffic blocked")
	}
}

func serverName(s server, verbose bool) string {
	if verbose && s.Label != s.ID {
		return fmt.Sprintf("%s (%s)", s.Label, s.ID)
	}
	return s.Label
}
