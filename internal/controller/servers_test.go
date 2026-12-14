package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/d1ys3nk0/sbm/internal/inputs"
)

var (
	firstServerID  = "sub-" + strings.Repeat("a", 64)
	secondServerID = "sub-" + strings.Repeat("b", 64)
)

// Only the sing-box child lifecycle is real. Subscription, selector, GeoIP and
// download calls are controlled so assertions never depend on internet access.
type testServerNetwork struct {
	mu         sync.Mutex
	active     string
	probe      string
	reject     string
	healthy    map[string]bool
	routeFails bool
}

const testRouteURL = "https://example.org/route"

func (n *testServerNetwork) run(_ context.Context, input, executable string, args ...string) result {
	n.mu.Lock()
	defer n.mu.Unlock()
	switch executable {
	case "/usr/bin/pgrep":
		return result{code: 1}
	case "/usr/bin/curl":
		target := args[len(args)-1]
		switch target {
		case bodyCheckURL:
			if n.healthy[n.probe] {
				return result{stdout: "200 32768"}
			}
			return result{code: 28}
		case bodyFallbackURL:
			if n.healthy[n.probe] {
				return result{stdout: "206 32768"}
			}
			return result{code: 28}
		}
		if strings.Contains(target, "/proxies/") {
			for i, arg := range args {
				if arg != "--data" {
					continue
				}
				var selection struct{ Name string }
				if err := json.Unmarshal([]byte(args[i+1]), &selection); err != nil {
					return result{code: 1}
				}
				if strings.HasSuffix(target, "/"+probeSelector) {
					n.probe = selection.Name
				} else if selection.Name == n.reject {
					return result{code: 1}
				} else {
					n.active = selection.Name
				}
				return result{}
			}
			return result{stdout: fmt.Sprintf(`{"now":%q}`, n.active)}
		}
		if strings.Contains(input, testRouteURL) && !n.routeFails {
			return result{stdout: "200"}
		}
	}
	return result{}
}

func TestManualServerProbeAndRollback(t *testing.T) {
	c := testController(t)
	ctx := context.Background()
	network := &testServerNetwork{
		active: firstServerID, healthy: map[string]bool{firstServerID: true},
	}
	c.runCommand = network.run
	selection := &sessionServers{
		c: c, proxy: proxyConfig{Secret: "test", Traffic: "PROXY", Nodes: []string{firstServerID, secondServerID}},
		path: c.path("server-selection-office.json"),
	}
	assertSelection := func(active, pin string) {
		t.Helper()
		saved, err := readServerPin(selection.path)
		if err != nil || network.active != active || selection.pin != pin || saved != pin {
			t.Fatalf("active=%q pin=%q saved=%q error=%v", network.active, selection.pin, saved, err)
		}
	}

	if err := selection.selectServer(ctx, secondServerID, &healthCheck{}); err == nil || !strings.Contains(err.Error(), "download check") {
		t.Fatalf("unhealthy manual selection: %v", err)
	}
	assertSelection(firstServerID, "")

	network.healthy[secondServerID] = true
	network.reject = secondServerID
	if err := selection.selectServer(ctx, secondServerID, &healthCheck{}); err == nil {
		t.Fatal("expected the selector failure to be reported")
	}
	assertSelection(firstServerID, "")

	network.reject = ""
	path := selection.path
	selection.path = c.path("missing/office.json")
	if err := selection.selectServer(ctx, secondServerID, &healthCheck{}); err == nil || !strings.Contains(err.Error(), "Could not save") {
		t.Fatalf("preference write: %v", err)
	}
	assertSelection(firstServerID, "")
	selection.path = path

	if err := selection.selectServer(ctx, secondServerID, &healthCheck{}); err != nil {
		t.Fatal(err)
	}
	assertSelection(secondServerID, secondServerID)

	network.healthy[secondServerID] = false
	if active, issue, err := selection.checkPinned(&healthCheck{}); active != "" || !strings.Contains(issue, "unavailable") || err != nil {
		t.Fatalf("failed pin check: active=%q issue=%q error=%v", active, issue, err)
	}
	assertSelection(unavailableNode, secondServerID)

	network.healthy[secondServerID] = true
	if active, issue, err := selection.checkPinned(&healthCheck{}); active != secondServerID || issue != "" || err != nil {
		t.Fatalf("recovered pin check: active=%q issue=%q error=%v", active, issue, err)
	}
	assertSelection(secondServerID, secondServerID)
}

func TestQueuedServerRequestStaysWithOldSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := &serverControl{requests: make(chan serverRequest), done: make(chan struct{})}
		old.snapshot.Store(&serverSnapshot{servers: []server{{ID: secondServerID}}})
		d := &daemon{servers: old}
		result := make(chan error, 1)
		go func() {
			_, err := d.handleServers(Request{Action: "select", ServerID: secondServerID})
			result <- err
		}()
		synctest.Wait()

		next := &serverControl{requests: make(chan serverRequest, 1), done: make(chan struct{})}
		next.snapshot.Store(&serverSnapshot{})
		d.mu.Lock()
		d.servers = next
		close(old.done)
		d.mu.Unlock()
		if err := <-result; err == nil || !strings.Contains(err.Error(), "session ended") {
			t.Fatalf("stale selection: %v", err)
		}
		if len(next.requests) != 0 {
			t.Fatal("stale selection reached the replacement session")
		}
	})
}

func TestSubscriptionSelectionAcrossSessions(t *testing.T) {
	c := testController(t)
	root, err := os.MkdirTemp("/tmp", "sbm-servers-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	c.root = root
	if err := os.Mkdir(c.path("profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	policy(t, c)
	binary := filepath.Join(c.root, "test-sing-box")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nif [ \"$1\" = run ]; then exec /bin/sleep 60; fi\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	c.bin = binary
	c.geoipUpdates = make(chan chan error)
	if err := writeJSON(c.path("route-checks.json"), []routeCheck{{Name: "route", URL: testRouteURL}}); err != nil {
		t.Fatal(err)
	}
	network := &testServerNetwork{
		active: unavailableNode, healthy: map[string]bool{firstServerID: true, secondServerID: true},
	}
	stalled := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	c.runCommand = func(ctx context.Context, input, binary string, args ...string) result {
		if strings.Contains(input, testRouteURL) {
			network.mu.Lock()
			fail := network.routeFails
			network.mu.Unlock()
			if fail {
				once.Do(func() {
					close(stalled)
					select {
					case <-release:
					case <-ctx.Done():
					}
				})
			}
		}
		return network.run(ctx, input, binary, args...)
	}
	resetSelector := func() {
		network.mu.Lock()
		defer network.mu.Unlock()
		network.active = unavailableNode
	}
	c.geoipUpdate = func(_ context.Context, _ bool, _ map[string]any, activate func() error) error {
		if activate == nil {
			return nil
		}
		resetSelector()
		return activate()
	}

	profile, err := c.sourcePath("office")
	if err != nil {
		t.Fatal(err)
	}
	subscription := func(secondLabel string) inputs.Snapshot {
		snapshot := inputs.Snapshot{
			URL:    "https://example.org",
			Nodes:  []map[string]any{{"type": "vless", "tag": firstServerID}},
			Labels: map[string]string{firstServerID: "North"},
		}
		if secondLabel != "" {
			snapshot.Nodes = append(snapshot.Nodes, map[string]any{"type": "vless", "tag": secondServerID})
			snapshot.Labels[secondServerID] = secondLabel
		}
		return snapshot
	}
	if err := writeJSON(profile, subscription("North")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &daemon{ctx: ctx, root: c.root, controller: c, status: Status{State: "stopped"}}
	t.Cleanup(func() {
		cancel()
		d.control.Lock()
		defer d.control.Unlock()
		if err := d.stopWorker(); err != nil {
			t.Error(err)
		}
	})
	background, err := net.Listen("unix", c.path("control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { background.Close() })
	go func() {
		for {
			conn, err := background.Accept()
			if err != nil {
				return
			}
			go d.serve(conn)
		}
	}()
	socket := "control.sock"
	send := func(req Request) statusReply {
		t.Helper()
		client, err := net.Dial("unix", c.path(socket))
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		client.SetDeadline(time.Now().Add(5 * time.Second))
		if err := json.NewEncoder(client).Encode(req); err != nil {
			t.Fatal(err)
		}
		var reply statusReply
		if err := json.NewDecoder(client).Decode(&reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	solicit := func(action, id string) statusReply {
		t.Helper()
		return send(Request{Action: action, ServerID: id})
	}
	assertOverride := func(operation string, present bool) {
		t.Helper()
		previous, _ := c.active()
		reply := send(Request{Action: "route-override", RouteOverride: &overrideEdit{"proxy", operation, "51.250.106.204"}})
		if reply.Error != "" || reply.OverrideChanged == nil || !*reply.OverrideChanged {
			t.Fatalf("route override %s: %+v", operation, reply)
		}
		generation, err := c.active()
		if err != nil || generation == previous || generation == "" {
			t.Fatalf("route override did not switch generation: %q, %v", generation, err)
		}
		var config map[string]any
		if err := readJSON(c.path(generation), &config); err != nil {
			t.Fatal(err)
		}
		rules, _ := json.Marshal(object(config["route"])["rules"])
		if actual := strings.Contains(string(rules), "51.250.106.204/32"); actual != present {
			t.Fatalf("route override was not applied before its reply: %s", rules)
		}
	}
	startBackground := func() {
		t.Helper()
		resetSelector()
		if _, _, err := d.handle(Request{Action: "start", Profile: "office"}); err != nil {
			t.Fatal(err)
		}
	}
	waitStatus := func(mode, active, issue string) statusReply {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			reply := solicit("status", "")
			if reply.ServerStatus != nil && reply.SelectionMode == mode && nodeID(reply.ActiveServer) == active && strings.Contains(reply.SelectionIssue, issue) {
				return reply
			}
			if time.Now().After(deadline) {
				t.Fatalf("unexpected status: %+v, %+v", reply, reply.ServerStatus)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	stop := func() {
		t.Helper()
		if reply := solicit("stop", ""); reply.Error != "" {
			t.Fatal(reply.Error)
		}
	}

	if reply := solicit("servers", ""); reply.Error == "" {
		t.Fatal("listed servers without an active subscription")
	}
	ready, foregroundDone := make(chan error, 1), make(chan error, 1)
	foreground := &daemon{ctx: ctx, root: c.root, controller: c, status: Status{State: "stopped"}, foreground: true}
	go func() { foregroundDone <- foregroundSession(ctx, foreground, "office", ready) }()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	socket = "foreground.sock"
	if reply := waitStatus("auto", firstServerID, ""); reply.Mode != "foreground" || reply.Health != "healthy" {
		t.Fatalf("initial status: %+v", reply)
	}
	list := solicit("servers", "")
	if len(list.Servers) != 2 || list.Servers[0].Label != list.Servers[1].Label || list.Servers[1].ID != secondServerID {
		t.Fatalf("duplicate labels did not retain separate IDs: %+v", list.Servers)
	}
	network.mu.Lock()
	network.healthy[secondServerID] = false
	network.mu.Unlock()
	if reply := solicit("select", secondServerID); reply.Error == "" {
		t.Fatal("unhealthy server accepted")
	}
	if reply := solicit("status", ""); reply.Checking || reply.LastCheck == nil || reply.LastCheck.Trigger != "startup" || reply.Health != "healthy" || nodeID(reply.ActiveServer) != firstServerID {
		t.Fatal("rejected selection displaced current health")
	}
	network.mu.Lock()
	network.healthy[secondServerID] = true
	network.routeFails = true
	network.mu.Unlock()
	selected := make(chan error, 1)
	go func() { _, err := c.request(ctx, Request{Action: "select", ServerID: secondServerID}); selected <- err }()
	select {
	case <-stalled:
	case <-time.After(5 * time.Second):
		t.Fatal("route check did not start")
	}
	readCtx, stopRead := context.WithTimeout(ctx, time.Second)
	progress, err := c.request(readCtx, Request{Action: "status"})
	stopRead()
	close(release)
	if err != nil || !progress.Checking || progress.LastCheck == nil || progress.LastCheck.Trigger != "startup" {
		t.Errorf("status during check: %+v %v", progress, err)
	}
	if err := <-selected; err != nil {
		t.Fatal(err)
	}
	if reply := solicit("status", ""); reply.Error != "" || reply.ServerStatus == nil || nodeID(reply.ActiveServer) != secondServerID || nodeID(reply.PinnedServer) != secondServerID {
		t.Fatalf("foreground select: %+v, %+v", reply, reply.ServerStatus)
	}
	var listing bytes.Buffer
	printServers(&listing, solicit("servers", ""))
	if !strings.Contains(listing.String(), secondServerID+" [pinned] [active]") {
		t.Fatalf("manual server markers missing: %q", listing.String())
	}
	if reply := waitStatus("manual", secondServerID, "route check failed"); reply.Health != "unhealthy" {
		t.Fatalf("failed route health: %+v", reply)
	}
	for _, flags := range [][]string{nil, {"-v"}, {"--json"}} {
		var out bytes.Buffer
		if err := mainContext(ctx, append([]string{"status"}, flags...), nil, &out, func() (*controller, error) { return c, nil }); err != nil {
			t.Fatal(err)
		}
		want := []string{"Active server: North", "Last healthy:", "Last check:", "Reason: Route check", "route"}
		if len(flags) > 0 {
			if flags[0] == "--json" {
				want = []string{`"last_check"`, `"last_healthy"`, `"trigger":"selection"`, firstServerID, secondServerID}
			}
			want = append(want, "Cloudflare", "OVH", secondServerID)
		}
		for _, part := range want {
			if !strings.Contains(out.String(), part) {
				t.Errorf("missing %q in %s", part, out.String())
			}
		}
		if strings.Contains(out.String(), testRouteURL) {
			t.Fatal("exposed route URL")
		}
	}
	network.mu.Lock()
	network.routeFails = false
	network.mu.Unlock()
	if reply := solicit("update-geoip", ""); reply.Error != "" {
		t.Fatalf("GeoIP activation: %s", reply.Error)
	}
	if reply := waitStatus("manual", secondServerID, ""); reply.Health != "healthy" || reply.LastCheck == nil || reply.LastCheck.Trigger != "geoip" {
		t.Fatalf("post-GeoIP health: %+v", reply)
	}
	assertOverride("add", true)
	waitStatus("manual", secondServerID, "")
	stop()
	select {
	case err := <-foregroundDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("foreground session did not stop")
	}
	socket = "control.sock"

	c.fetchContext = func(context.Context, string, string) (inputs.Snapshot, error) {
		return subscription("Renamed"), nil
	}
	startBackground()
	if reply := waitStatus("manual", secondServerID, ""); reply.Mode != "background" || reply.PinnedServer.Label != "Renamed" || reply.LastCheck == nil || reply.LastCheck.Trigger != "startup" {
		t.Fatalf("restarted status: %+v, %+v", reply, reply.ServerStatus)
	}
	assertOverride("del", false)
	waitStatus("manual", secondServerID, "")
	stop()

	c.fetchContext = func(context.Context, string, string) (inputs.Snapshot, error) {
		return subscription(""), nil
	}
	startBackground()
	if reply := waitStatus("manual", "", "missing"); nodeID(reply.PinnedServer) != secondServerID || reply.Health != "unhealthy" || reply.LastHealthy != nil || reply.LastCheck == nil || !reply.LastCheck.Blocked {
		t.Fatalf("missing pin status: %+v, %+v", reply, reply.ServerStatus)
	}
	if reply := solicit("select", autoServer); reply.Error != "" || reply.ServerStatus == nil || reply.SelectionMode != "auto" || nodeID(reply.ActiveServer) != firstServerID {
		t.Fatalf("immediate Auto resume: %+v, %+v", reply, reply.ServerStatus)
	}
	stop()
	startBackground()
	waitStatus("auto", firstServerID, "")
	stop()
}

func nodeID(s *server) string {
	if s == nil {
		return ""
	}
	return s.ID
}
