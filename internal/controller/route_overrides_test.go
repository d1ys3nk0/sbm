package controller

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestRouteOverrideRejectsSameCanonicalEntryAcrossLists(t *testing.T) {
	for _, pair := range [][2]string{{"51.250.106.204", "51.250.106.204/32"}, {"Example.COM.", "example.com"}, {"192.168.10.1/16", "192.168.0.0/16"}} {
		c := testController(t)
		if _, err := c.editIdleRouteOverrides(overrideEdit{"direct", "add", pair[0]}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.editIdleRouteOverrides(overrideEdit{"proxy", "add", pair[1]}); err == nil || !strings.Contains(err.Error(), "direct list") {
			t.Fatalf("expected a direct-list conflict for %q, got %v", pair, err)
		}
		state, err := c.readRouteOverrides()
		if err != nil || len(state.Direct) != 1 || len(state.Proxy) != 0 {
			t.Fatalf("lists after conflict = %+v, %v", state, err)
		}
	}
}

func TestRouteOverridePublishesOnlyAfterActivation(t *testing.T) {
	for _, reject := range []bool{false, true} {
		c := testController(t)
		previous := enable(t, c)
		base := overrideTestBase()
		var attempted []string
		generation, err := c.editActiveRouteOverrides(context.Background(), "main", previous, base,
			overrideEdit{"proxy", "add", "51.250.106.204"}, func(_ context.Context, candidate string) error {
				attempted = append(attempted, candidate)
				active, _ := c.active()
				state, _ := c.readRouteOverrides()
				if active != previous || len(state.Proxy) != 0 {
					t.Fatalf("published before readiness: %s %+v", active, state)
				}
				if candidate != previous && reject {
					return errors.New("candidate did not start")
				}
				return nil
			})
		active, _ := c.active()
		state, _ := c.readRouteOverrides()
		if reject {
			if err == nil || generation != "" || active != previous || len(state.Proxy) != 0 || len(attempted) != 2 || attempted[1] != previous {
				t.Fatalf("rollback: generation=%q active=%q lists=%+v restarts=%v err=%v", generation, active, state, attempted, err)
			}
		} else if err != nil || generation == "" || active != generation || !slices.Equal(state.Proxy, []string{"51.250.106.204"}) || !slices.Equal(attempted, []string{generation}) {
			t.Fatalf("activation: generation=%q active=%q lists=%+v restarts=%v err=%v", generation, active, state, attempted, err)
		}
	}
}

func overrideTestBase() map[string]any {
	return map[string]any{
		"inbounds": []any{map[string]any{"type": "tun", "tag": "tun"}},
		"outbounds": []any{
			map[string]any{"type": "selector", "tag": "PROXY"},
			map[string]any{"type": "selector", "tag": probeSelector},
		},
		"route": map[string]any{"rules": []any{
			map[string]any{"inbound": []string{macOSDNSTag}, "action": "hijack-dns"},
			map[string]any{"inbound": []string{"sbm-probe"}, "outbound": probeSelector},
			map[string]any{"rule_set": []string{"geoip-ru"}, "outbound": "DIRECT"},
		}},
	}
}

func TestRouteOverridePrecedencePreservesManagedRules(t *testing.T) {
	base := overrideTestBase()
	lists := routeOverrides{
		Direct: []string{"example.com", "192.168.0.0/16"},
		Proxy:  []string{"app.example.com", "192.168.1.10", "2001:db8::/32"},
	}
	generated := withRouteOverrides(base, lists)
	rules := array(object(generated["route"])["rules"])
	if len(rules) != 9 {
		t.Fatalf("unexpected generated rules: %#v", rules)
	}
	for i, want := range []map[string]any{
		{"domain_suffix": []string{"app.example.com"}, "outbound": "PROXY", "action": "route"},
		{"domain_suffix": []string{"example.com"}, "outbound": "sbm-direct", "action": "route"},
		{"ip_cidr": []string{"192.168.1.10/32"}, "outbound": "PROXY", "action": "route"},
		{"ip_cidr": []string{"2001:db8::/32"}, "outbound": "PROXY", "action": "route"},
		{"ip_cidr": []string{"192.168.0.0/16"}, "outbound": "sbm-direct", "action": "route"},
	} {
		if !reflect.DeepEqual(rules[i+3], want) {
			t.Errorf("override %d = %#v, want %#v", i, rules[i+3], want)
		}
	}
	original := array(object(base["route"])["rules"])
	if len(original) != 3 || !reflect.DeepEqual(rules[:2], original[:2]) ||
		object(rules[2])["action"] != "sniff" || !reflect.DeepEqual(rules[8], original[2]) {
		t.Fatalf("managed or existing rules moved unexpectedly: %#v", rules)
	}
}

func TestRouteOverrideConcurrentEditsAndNoOps(t *testing.T) {
	c := testController(t)
	var jobs sync.WaitGroup
	for _, entry := range []string{"192.168.0.0/16", "Example.COM.", "2001:db8::1"} {
		jobs.Go(func() {
			if changed, err := c.editIdleRouteOverrides(overrideEdit{"direct", "add", entry}); err != nil || !changed {
				t.Errorf("add %s returned %t, %v", entry, changed, err)
			}
		})
	}
	jobs.Wait()
	for _, edit := range []overrideEdit{
		{"direct", "add", "EXAMPLE.COM"},
		{"proxy", "del", "192.168.1.10"},
	} {
		if changed, err := c.editIdleRouteOverrides(edit); err != nil || changed {
			t.Errorf("no-op %+v returned %t, %v", edit, changed, err)
		}
	}
	if changed, err := c.editIdleRouteOverrides(overrideEdit{"proxy", "add", "192.168.1.10"}); err != nil || !changed {
		t.Fatalf("specific proxy entry should be allowed: %t, %v", changed, err)
	}
	state, err := c.readRouteOverrides()
	if err != nil || !slices.Equal(state.Direct, []string{"192.168.0.0/16", "2001:db8::1", "example.com"}) ||
		!slices.Equal(state.Proxy, []string{"192.168.1.10"}) {
		t.Fatalf("persisted lists = %+v, %v", state, err)
	}
}

func TestRouteOverridesRejectInvalidInput(t *testing.T) {
	for _, invalid := range []string{"", "*.example.com", "https://example.com", "example.com:443", "192.168.0.0/33", "fe80::1%en0"} {
		if _, err := (overrideEdit{"proxy", "add", invalid}).validate(); err == nil {
			t.Errorf("accepted invalid entry %q", invalid)
		}
	}
}
