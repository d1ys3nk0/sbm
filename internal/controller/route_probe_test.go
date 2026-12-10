package controller

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestProbeReportsObservedRoutes(t *testing.T) {
	for _, test := range []struct {
		name, outboundType string
		chain              []string
	}{
		{"direct", "direct", []string{"egress"}},
		{"proxied", "vless", []string{"egress", "PROXY"}},
		{"blocked", "block", []string{"egress", "PROXY"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			output, destination, err := runRouteProbe(t, test.outboundType, func(_ *controller, source, destination netip.AddrPort) []any {
				return []any{
					probeRecord(source, netip.AddrPortFrom(netip.MustParseAddr("192.0.2.1"), destination.Port()), "unrelated"),
					probeRecord(source, destination, test.chain...),
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			outbound := "egress"
			if len(test.chain) == 2 {
				outbound = "PROXY -> egress"
			}
			for _, want := range []string{"Route: " + test.name, "Profile: main", destination.String(), "Outbound: " + outbound, "Rule: final"} {
				if !strings.Contains(output, want) {
					t.Errorf("missing %q in %s", want, output)
				}
			}
		})
	}
}

func TestProbeRemainsInconclusiveWithOnlyUnrelatedConnections(t *testing.T) {
	output, _, err := runRouteProbe(t, "direct", func(_ *controller, source, destination netip.AddrPort) []any {
		otherSource := netip.AddrPortFrom(source.Addr(), source.Port()-1)
		return []any{probeRecord(otherSource, destination, "egress")}
	})
	if err == nil || !strings.Contains(err.Error(), "No matching connection") || output != "" {
		t.Fatalf("output = %q, error = %v", output, err)
	}
}

func TestProbeDiscardsRouteAfterSessionChanges(t *testing.T) {
	output, _, err := runRouteProbe(t, "direct", func(c *controller, source, destination netip.AddrPort) []any {
		if err := os.Remove(c.path("active.json")); err != nil {
			t.Error(err)
		}
		return []any{probeRecord(source, destination, "egress")}
	})
	if err == nil || !strings.Contains(err.Error(), "session changed") || output != "" {
		t.Fatalf("output = %q, error = %v", output, err)
	}
}

func runRouteProbe(t *testing.T, outboundType string, records func(*controller, netip.AddrPort, netip.AddrPort) []any) (string, netip.AddrPort, error) {
	t.Helper()
	c := testController(t)
	generation := enable(t, c)
	config := map[string]any{
		"experimental": map[string]any{"clash_api": map[string]any{"secret": "test-secret"}},
		"outbounds":    []any{map[string]any{"type": outboundType, "tag": "egress"}},
	}
	if err := writeJSON(c.path(generation), config); err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	destination := listener.Addr().(*net.TCPAddr).AddrPort()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	ready := make(chan struct{})
	var source netip.AddrPort
	go func() {
		conn, err := listener.AcceptTCP()
		if err == nil {
			defer conn.Close()
			source = conn.RemoteAddr().(*net.TCPAddr).AddrPort()
			close(ready)
			<-ctx.Done()
		}
	}()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/connections" || r.Header.Get("Authorization") != "Bearer test-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		select {
		case <-ready:
			_ = json.NewEncoder(w).Encode(map[string]any{"connections": records(c, source, destination)})
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(api.Close)
	err = c.probeRoute(ctx, probeTarget{host: "127.0.0.1", port: destination.Port()}, api.URL)
	return c.out.(interface{ String() string }).String(), destination, err
}

func probeRecord(source, destination netip.AddrPort, chain ...string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{
			"network": "tcp", "sourceIP": source.Addr().String(), "sourcePort": strconv.Itoa(int(source.Port())),
			"destinationIP": destination.Addr().String(), "destinationPort": destination.Port(),
		},
		"chains": chain, "rule": "final",
	}
}

func TestProbeRejectsInvalidCLIInputs(t *testing.T) {
	for _, args := range [][]string{
		{"probe"}, {"probe", "https://example.com"}, {"probe", "example.com:443"},
		{"probe", "example.com", "--port", "0"}, {"probe", "example.com", "--port", "65536"},
	} {
		if err := Main(args, strings.NewReader(""), io.Discard, io.Discard); err != ErrUsage {
			t.Errorf("Main(%v) returned %v", args, err)
		}
	}
}

func TestProbeParsesDefaultAndCustomPorts(t *testing.T) {
	for _, test := range []struct {
		args []string
		want probeTarget
	}{
		{[]string{"chatgpt.com"}, probeTarget{"chatgpt.com", 443}},
		{[]string{"2001:db8::1", "--port", "32123"}, probeTarget{"2001:db8::1", 32123}},
	} {
		if got, err := parseProbeTarget(test.args); err != nil || got != test.want {
			t.Errorf("parseProbeTarget(%v) = %+v, %v", test.args, got, err)
		}
	}
}
