package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestStatusOptionsOffline(t *testing.T) {
	c := testController(t)
	for _, tc := range []struct {
		args        []string
		valid, json bool
	}{
		{[]string{"-v"}, true, false},
		{[]string{"--verbose"}, true, false},
		{[]string{"--json", "-v"}, true, true},
		{[]string{"--verbose", "--json"}, true, true},
		{[]string{"-v", "--verbose"}, false, false},
		{[]string{"--json", "--json"}, false, false},
	} {
		args := tc.args
		var out bytes.Buffer
		err := mainContext(t.Context(), append([]string{"status"}, args...), nil, &out, func() (*controller, error) { return c, nil })
		if !tc.valid {
			if err != ErrUsage {
				t.Errorf("%v: expected usage error, got %v", args, err)
			}
			continue
		}
		if err != nil || !strings.Contains(out.String(), "stopped") || json.Valid(out.Bytes()) != tc.json {
			t.Errorf("%v: %v %s", args, err, out.String())
		}
	}
}

func TestFailedAutomaticCheckDiagnostics(t *testing.T) {
	c := testController(t)
	generation := enable(t, c)
	network := testServerNetwork{active: "office"}
	c.runCommand = network.run
	h := &healthCheck{}
	active, issue, err := c.checkSessionServer(t.Context(), generation, proxyConfig{Secret: "private-secret", Traffic: "proxy", Nodes: []string{"office", "home", "travel", "fourth"}}, nil, h)
	if err != nil || active != "" || issue == "" || !h.Blocked || len(h.Attempts) != 3 {
		t.Fatalf("unexpected failover: %+v %v", h, err)
	}
	for i, id := range []string{"office", "home", "travel"} {
		a := h.Attempts[i]
		if a.Server.ID != id || len(a.Downloads) != 2 || a.Downloads[0].Reason != "timeout" || a.Downloads[1].Reason != "timeout" {
			t.Fatalf("attempt %d: %+v", i, a)
		}
	}
}

func TestDownloadFailureDetails(t *testing.T) {
	c := testController(t)
	for _, tc := range []struct {
		r      result
		reason string
	}{
		{result{code: 6}, "DNS"}, {result{code: 7}, "connection"}, {result{code: 60}, "TLS"},
		{result{code: 22, stdout: "503 0"}, "HTTP 503"},
		{result{stdout: "200 513"}, "size mismatch"},
		{result{stdout: "200 32768 private-secret"}, "invalid"},
	} {
		c.runCommand = func(_ context.Context, _, _ string, _ ...string) result { return tc.r }
		a := c.downloads("private-secret")
		data, _ := json.Marshal(a)
		if a.passed() || !strings.Contains(a.Downloads[0].Reason, tc.reason) || bytes.Contains(data, []byte("private-secret")) {
			t.Errorf("%s: %s", tc.reason, data)
		}
	}
}

func TestRouteFailureDetails(t *testing.T) {
	c := testController(t)
	if err := writeJSON(c.path("route-checks.json"), []routeCheck{{Name: "direct", URL: "https://private.example"}, {Name: "proxy", URL: "https://private.example/key"}, {Name: "tailnet", URL: "https://private.example"}}); err != nil {
		t.Fatal(err)
	}
	count := 0
	c.runCommand = func(_ context.Context, _, _ string, _ ...string) result {
		count++
		if count == 1 {
			return result{stdout: "200"}
		}
		return result{code: 28}
	}
	h := &healthCheck{}
	if c.checkRoutes(t.Context(), h) == nil || count != 2 || len(h.Routes) != 3 || h.Routes[2].Outcome != "skipped" || h.Routes[2].Expected != 200 || !strings.Contains(h.Reason, "timeout") || !strings.Contains(h.Reason, "proxy") {
		t.Fatalf("route results: %+v", h)
	}
}

func TestStatusWithOlderDaemon(t *testing.T) {
	var s statusReply
	if err := json.Unmarshal([]byte(`{"state":"running","health":"unhealthy","selection_mode":"manual","selection_issue":"pin missing"}`), &s); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	printDiagnostics(&out, s, true, testController(t).now())
	if !strings.Contains(out.String(), "pin missing") || !strings.Contains(out.String(), "Last check: unavailable") || !strings.Contains(out.String(), "Active server: unknown") {
		t.Fatal(out.String())
	}
}

func TestStatusDuringFailover(t *testing.T) {
	var s statusReply
	if err := json.Unmarshal([]byte(`{"state":"running","selection_mode":"auto","active_server":{"id":"a","label":"Paris"},"check_in_progress":true,"last_check":{"completed_at":"1970-01-01T00:16:32Z","duration_ms":42}}`), &s); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	printDiagnostics(&out, s, false, testController(t).now())
	if !strings.Contains(out.String(), "Last check: 8s ago (42 ms)") || !strings.Contains(out.String(), "Active server at last check: Paris") {
		t.Fatal(out.String())
	}
}
