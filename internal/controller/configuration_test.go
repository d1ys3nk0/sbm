package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/d1ys3nk0/sbm/internal/inputs"
)

func configuredController(t *testing.T) *controller {
	t.Helper()
	c := testController(t)
	c.configRoot = filepath.Join(t.TempDir(), "config")
	for _, dir := range []string{c.configRoot, c.configPath("profiles"), c.configPath("policies"), c.path("subscriptions")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestIndependentProfilesAndPolicies(t *testing.T) {
	c := configuredController(t)
	for _, name := range []string{"office", "home"} {
		node := map[string]any{"type": "socks", "tag": name, "server": "example.invalid"}
		if err := writeJSON(c.configPath("profiles/"+name+".json"), profileDefinition{Type: "manual", Outbounds: []map[string]any{node}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"travel", "local"} {
		policy := map[string]any{"outbounds": []any{map[string]any{"type": "selector", "tag": name}}, "route": map[string]any{"final": name}}
		if err := writeJSON(c.configPath("policies/"+name+".json"), policy); err != nil {
			t.Fatal(err)
		}
	}
	var selectedProfile string
	c.runCommand = func(_ context.Context, _, _ string, args ...string) result {
		if strings.HasPrefix(args[2], c.root+string(filepath.Separator)) {
			t.Error("check created a candidate under state")
		}
		var generated map[string]any
		if err := readJSON(args[2], &generated); err != nil {
			t.Error(err)
			return result{code: 1}
		}
		if object(array(generated["outbounds"])[0])["tag"] != c.policyName || object(generated["route"])["final"] != c.policyName {
			t.Error("generated configuration omitted selected policy")
		}
		if !reflect.DeepEqual(array(object(array(generated["outbounds"])[1])["outbounds"]), []any{selectedProfile}) {
			t.Error("generated configuration omitted selected profile")
		}
		return result{}
	}
	for _, policy := range []string{"travel", "local"} {
		c.policyName = policy
		for _, profile := range []string{"office", "home"} {
			selectedProfile = profile
			if err := c.check(profile); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, file := range []string{"active.json", "desired.json", "operation.lock"} {
		if _, err := os.Lstat(c.path(file)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("check wrote %s", file)
		}
	}
	if err := writeJSON(c.configPath("policies/bad.json"), map[string]any{"outbounds": []any{
		map[string]any{"type": "selector", "tag": "proxy"}, map[string]any{"type": "socks", "tag": "embedded"},
	}}); err != nil {
		t.Fatal(err)
	}
	c.policyName = "bad"
	if err := c.check("office"); err == nil {
		t.Fatal("check accepted policy with an embedded node")
	}
}

func TestSubscriptionRefreshKeepsDefinitionAndUsesValidatedCache(t *testing.T) {
	c := configuredController(t)
	policy := map[string]any{"outbounds": []any{map[string]any{"type": "selector", "tag": "proxy"}}}
	if err := writeJSON(c.configPath("policies/travel.json"), policy); err != nil {
		t.Fatal(err)
	}
	c.policyName = "travel"
	source := "https://example.invalid/subscription"
	tag := "first"
	c.fetch = func(string, string) (inputs.Snapshot, error) {
		return inputs.Snapshot{Nodes: []map[string]any{{"tag": tag, "type": "socks", "server": "example.invalid"}}}, nil
	}
	if err := c.subscribe("office", source); err != nil {
		t.Fatal(err)
	}
	path := c.configPath("profiles/office.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tag = "replacement"
	if err := c.prepare("office", false); err != nil {
		t.Fatal(err)
	}
	c.fetch = func(string, string) (inputs.Snapshot, error) { return inputs.Snapshot{}, errors.New("offline") }
	if err := c.prepare("office", false); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) {
		t.Fatal("refresh changed subscription definition", err)
	}
	var profile savedProfile
	if err := c.readProfile(path, &profile); err != nil || profile.Nodes[0]["tag"] != "replacement" {
		t.Fatal("refresh did not preserve validated snapshot", err)
	}
}

func TestAcceptedPairLifecycle(t *testing.T) {
	c := configuredController(t)
	if err := writeJSON(c.configPath("profiles/office.json"), profileDefinition{Type: "manual", Outbounds: []map[string]any{
		{"type": "socks", "tag": "node", "server": "example.invalid"},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, policy := range []string{"travel", "local"} {
		if err := writeJSON(c.configPath("policies/"+policy+".json"), map[string]any{"outbounds": []any{
			map[string]any{"type": "selector", "tag": "proxy"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	d := daemon{ctx: t.Context(), root: c.root, controller: c, status: Status{State: "stopped"},
		run: func(ctx context.Context, _ sessionProfile, _ func(string), _ func(verifiedNode)) error {
			<-ctx.Done()
			return nil
		},
	}
	defer d.stopWorker()
	if _, _, err := d.handle(Request{Action: "start", Profile: "office", Policy: "unknown"}); err == nil {
		t.Fatal("accepted invalid policy")
	}
	if _, err := os.Lstat(c.path("desired.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid start wrote preferences")
	}
	status, done, err := d.handle(Request{Action: "start", Profile: "office", Policy: "travel"})
	if err != nil || done == nil || status.Policy != "travel" || status.SavedPolicy != "travel" {
		t.Fatal("start did not accept background pair", err)
	}
	if _, _, err := d.handle(Request{Action: "start", Policy: "local"}); err == nil {
		t.Fatal("changed the active pair")
	}
	if err := os.Remove(c.configPath("policies/travel.json")); err != nil {
		t.Fatal(err)
	}
	status, _, err = d.handle(Request{Action: "stop"})
	if err != nil || status.Policy != "" || status.SavedPolicy != "" || status.LastPolicy != "travel" {
		t.Fatal("stop did not preserve the last pair", err)
	}
	status, done, err = d.handle(Request{Action: "run", Policy: "local"})
	if err != nil || done == nil || status.Profile != "office" || status.LastPolicy != "local" || status.SavedProfile != "" {
		t.Fatal("foreground run did not preserve pair without boot intent", err)
	}
}

func TestAuthoredSubscriptionBootstrapsWithoutStaleFallback(t *testing.T) {
	c := configuredController(t)
	c.policyName = "travel"
	if err := writeJSON(c.configPath("policies/travel.json"), map[string]any{"outbounds": []any{
		map[string]any{"type": "selector", "tag": "proxy"},
	}}); err != nil {
		t.Fatal(err)
	}
	d := daemon{ctx: t.Context(), root: c.root, controller: c, status: Status{State: "stopped"},
		run: func(ctx context.Context, _ sessionProfile, _ func(string), _ func(verifiedNode)) error {
			<-ctx.Done()
			return nil
		},
	}
	defer d.stopWorker()
	for _, source := range []string{"https://example.invalid/first", "https://example.invalid/second"} {
		if err := writeJSON(c.configPath("profiles/office.json"), profileDefinition{Type: "subscription", URL: source}); err != nil {
			t.Fatal(err)
		}
		c.fetch = func(string, string) (inputs.Snapshot, error) { return inputs.Snapshot{}, errors.New("offline") }
		if err := c.check("office"); err == nil {
			t.Fatal("accepted unavailable subscription using stale nodes")
		}
		if _, _, err := d.handle(Request{Action: "start", Profile: "office", Policy: "travel"}); err == nil {
			t.Fatal("start accepted unavailable subscription using stale nodes")
		}
		saved, err := readPreferences(c.root)
		if err != nil || saved.Autostart {
			t.Fatal("rejected start turned on autostart", err)
		}
		c.fetch = func(url, _ string) (inputs.Snapshot, error) {
			if url != source {
				t.Fatal("fetched wrong subscription")
			}
			return inputs.Snapshot{Nodes: []map[string]any{{"tag": "node", "type": "socks", "server": "example.invalid"}}}, nil
		}
		if err := c.check("office"); err != nil {
			t.Fatal(err)
		}
		var cached savedProfile
		if err := c.readProfile(c.configPath("profiles/office.json"), &cached); err != nil || len(cached.Nodes) != 0 {
			t.Fatal("check saved a refreshed cache", err)
		}
		if _, done, err := d.handle(Request{Action: "start", Profile: "office", Policy: "travel"}); err != nil || done == nil {
			t.Fatal("start rejected validated subscription", err)
		}
		if err := c.readProfile(c.configPath("profiles/office.json"), &cached); err != nil || cached.URL != source || len(cached.Nodes) != 1 {
			t.Fatal("start did not save validated cache for the given source", err)
		}
		if _, _, err := d.handle(Request{Action: "stop"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClientDoesNotSendLegacyStartToOldDaemon(t *testing.T) {
	c := configuredController(t)
	root, err := os.MkdirTemp("/tmp", "sbm-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	c.root = root
	listener, err := net.Listen("unix", c.path("control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	oldAction := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var req Request
		_ = json.NewDecoder(conn).Decode(&req)
		oldAction <- req.Action
		if req.Action == "start" || req.Action == "toggle" {
			_ = json.NewEncoder(conn).Encode(Status{State: "connected"})
		} else {
			_ = json.NewEncoder(conn).Encode(Status{Error: "unsupported command"})
		}
	}()
	control, err := lockFile(t.Context(), c.path("control.lock"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = c.requestLocked(ctx, Request{Action: "start", Profile: "office", Policy: "travel"}, control)
	select {
	case action := <-oldAction:
		if action == "start" || action == "toggle" || err == nil {
			t.Fatal("old service could start the wrong policy")
		}
	case <-ctx.Done():
		t.Fatal("legacy service received no request")
	}
}

func TestPairRequestsReachSessionWithSelectedNodesAndPolicy(t *testing.T) {
	c := configuredController(t)
	root, err := os.MkdirTemp("/tmp", "sbm-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	c.root = root
	c.bin = c.path("fake-sing-box")
	if err := os.WriteFile(c.bin, []byte("#!/bin/sh\nexec /bin/sleep 60\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"office", "home"} {
		node := map[string]any{"type": "socks", "tag": name, "server": "example.invalid"}
		if err := writeJSON(c.configPath("profiles/"+name+".json"), profileDefinition{Type: "manual", Outbounds: []map[string]any{node}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"travel", "local"} {
		policy := map[string]any{"outbounds": []any{map[string]any{"type": "selector", "tag": name}}, "route": map[string]any{"final": name}}
		if err := writeJSON(c.configPath("policies/"+name+".json"), policy); err != nil {
			t.Fatal(err)
		}
	}
	network := testServerNetwork{active: unavailableNode, healthy: map[string]bool{"office": true, "home": true}}
	c.runCommand = func(ctx context.Context, input, binary string, args ...string) result {
		if binary == "/usr/bin/pgrep" || binary == "/usr/bin/curl" {
			return network.run(ctx, input, binary, args...)
		}
		if binary != c.bin {
			t.Errorf("unexpected external command %s", binary)
			return result{code: 1}
		}
		return result{}
	}
	listener, err := net.Listen("unix", c.path("control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	d := daemon{ctx: ctx, root: root, controller: c, status: Status{State: "stopped"}}
	defer d.stopWorker()
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			d.serve(conn)
		}
	}()
	defer func() { listener.Close(); <-serverDone }()
	var output bytes.Buffer
	runCLI := func(args ...string) error {
		output.Reset()
		return mainContext(ctx, args, strings.NewReader(""), &output, func() (*controller, error) {
			return c, nil
		})
	}
	for _, policy := range []string{"travel", "local"} {
		for _, profile := range []string{"office", "home"} {
			args := []string{"start", "-o", profile, "-p", policy}
			if policy == "local" {
				args = []string{"toggle", profile, "--policy", policy}
			}
			if err := runCLI(args...); err != nil {
				t.Fatal(err)
			}
			if err := runCLI("status", "--json"); err != nil {
				t.Fatal(err)
			}
			var status statusReply
			if err := json.Unmarshal(output.Bytes(), &status); err != nil || status.DesiredProfile != profile || status.DesiredPolicy != policy {
				t.Fatal("CLI did not accept selected pair", err)
			}
			for {
				if d.snapshot().LastCheck != nil {
					break
				}
				if !pause(ctx, 10*time.Millisecond) {
					t.Fatal("session never launched")
				}
			}
			if err := runCLI("status", "-v"); err != nil || !strings.Contains(output.String(), "Active server: "+profile+"\n") || !strings.Contains(output.String(), "download passed") {
				t.Fatalf("manual status: %v %s", err, output.String())
			}
			if err := runCLI("servers"); err == nil {
				t.Fatal("manual session exposed subscription selection")
			}
			generation, err := c.active()
			if err != nil || generation == "" {
				t.Fatal("session did not publish an active generation", err)
			}
			var runtime map[string]any
			if err := readJSON(c.path(generation), &runtime); err != nil {
				t.Fatal(err)
			}
			outbounds := array(runtime["outbounds"])
			if object(runtime["route"])["final"] != policy || !reflect.DeepEqual(array(object(outbounds[1])["outbounds"]), []any{profile}) {
				t.Fatal("session launched an incorrectly composed pair")
			}
			if err := runCLI("stop"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestStartAcceptanceFollowsVisibleDesiredRename(t *testing.T) {
	for _, renamed := range []bool{false, true} {
		c := configuredController(t)
		if err := writeJSON(c.configPath("profiles/office.json"), profileDefinition{Type: "manual", Outbounds: []map[string]any{
			{"type": "socks", "tag": "node", "server": "example.invalid"},
		}}); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(c.configPath("policies/travel.json"), map[string]any{"outbounds": []any{
			map[string]any{"type": "selector", "tag": "proxy"},
		}}); err != nil {
			t.Fatal(err)
		}
		d := daemon{ctx: t.Context(), root: c.root, controller: c, status: Status{State: "stopped"},
			run: func(ctx context.Context, _ sessionProfile, _ func(string), _ func(verifiedNode)) error {
				<-ctx.Done()
				return nil
			},
			replacePreferences: func(path string, value any) (bool, error) {
				if !renamed {
					return false, errors.New("injected rename failure")
				}
				if err := writeJSON(path, value); err != nil {
					t.Fatal(err)
				}
				return true, errors.New("injected directory sync failure")
			},
		}
		t.Cleanup(func() { _ = d.stopWorker() })
		status, done, err := d.handle(Request{Action: "start", Profile: "office", Policy: "travel"})
		if renamed != (err == nil && done != nil && status.SavedPolicy == "travel") {
			t.Fatal("start response disagreed with the desired rename", err)
		}
		saved, err := readPreferences(c.root)
		if err != nil || saved.Autostart != renamed {
			t.Fatal("boot intent disagreed with the start response", err)
		}
	}
}
