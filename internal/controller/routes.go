package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

type routeCheck struct {
	Name           string `json:"name"`
	URL            string `json:"url"`
	ExpectedStatus int    `json:"expected_status,omitempty"`
}

func (r routeCheck) expected() int {
	if r.ExpectedStatus == 0 {
		return 200
	}
	return r.ExpectedStatus
}

func (c *controller) checkRoutes(ctx context.Context, h *healthCheck) error {
	invalid := func() error {
		h.Reason = "Invalid route check configuration"
		return errors.New(h.Reason)
	}
	var checks []routeCheck
	if err := readJSON(c.configPath("route-checks.json"), &checks); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return invalid()
	}
	if len(checks) == 0 || len(checks) > 16 {
		return invalid()
	}
	seen := make(map[string]bool)
	for i, check := range checks {
		u, err := url.Parse(check.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(check.URL, "\r\n\x00") || !namePattern.MatchString(check.Name) || seen[check.Name] {
			return invalid()
		}
		seen[check.Name] = true
		status := check.expected()
		if status < 100 || status > 599 {
			return invalid()
		}
		start := time.Now()
		checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		result := c.runCommand(checkCtx, fmt.Sprintf("url = %q\n", check.URL), "/usr/bin/curl", "-q", "--config", "-", "-sS", "--max-time", "8", "--noproxy", "*", "-o", "/dev/null", "-w", "%{http_code}")
		p := measureProbe(checkCtx, check.Name, status, 0, start, result)
		cancel()
		h.Routes = append(h.Routes, p)
		if p.Outcome != "passed" {
			h.Reason = fmt.Sprintf("Route check %q: %s", check.Name, p.Reason)
			for _, skipped := range checks[i+1:] {
				if namePattern.MatchString(skipped.Name) {
					h.Routes = append(h.Routes, probeResult{Name: skipped.Name, Outcome: "skipped", Expected: skipped.expected()})
				}
			}
			return errors.New("Configured route check failed")
		}
	}
	return nil
}
