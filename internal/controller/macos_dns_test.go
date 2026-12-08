package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/d1ys3nk0/sbm/internal/inputs"
)

func TestSessionOwnsMacOSResolverUntilStop(t *testing.T) {
	c := testController(t)
	policy(t, c)
	path, _ := c.sourcePath("office")
	var saved map[string]any
	if err := readJSON(c.path("policy.json"), &saved); err != nil {
		t.Fatal(err)
	}
	saved["macos_dns"] = true
	saved["dns"] = map[string]any{"servers": []any{map[string]any{"type": "local", "tag": "local"}}}
	if err := writeJSON(c.path("policy.json"), saved); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(path, inputs.Snapshot{Nodes: []map[string]any{{"type": "vless", "tag": "node", "server": "192.0.2.1"}}}); err != nil {
		t.Fatal(err)
	}
	c.bin = filepath.Join(c.root, "test-sing-box")
	if err := os.WriteFile(c.bin, []byte("#!/bin/sh\nif [ \"$1\" = run ]; then exec /bin/sleep 60; fi\n"), 0700); err != nil {
		t.Fatal(err)
	}
	c.runCommand = func(_ context.Context, _, executable string, _ ...string) result {
		if executable == "/usr/bin/pgrep" {
			return result{code: 1}
		}
		return result{}
	}
	attached, detached := make(chan struct{}), make(chan struct{})
	c.openResolver = func(context.Context) (*resolverOverride, error) {
		close(attached)
		return &resolverOverride{close: func() { close(detached) }}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	running, done := make(chan struct{}, 1), make(chan error, 1)
	go func() {
		done <- c.runSession(ctx, "office", func(state string) {
			if state == "running" {
				running <- struct{}{}
			}
		}, func(verifiedNode) {}, nil)
	}()
	select {
	case <-running:
	case err := <-done:
		t.Fatalf("session exited before running: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("session did not start")
	}
	select {
	case <-attached:
	default:
		t.Fatal("session became running without its resolver")
	}
	select {
	case <-detached:
		t.Fatal("running session lost its resolver")
	default:
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("session did not stop")
	}
	select {
	case <-detached:
	default:
		t.Fatal("session stopped without releasing its resolver")
	}
}

func TestMacOSDNSRefusesAnOrdinaryFallbackResolver(t *testing.T) {
	const defaultDNS = `DNS configuration
resolver #1
  nameserver[0] : 127.0.0.1
resolver #2
  domain : corp.example
  nameserver[0] : 192.0.2.3
`
	const scopedDNS = `
DNS configuration (for scoped queries)
resolver #1
  nameserver[0] : 192.0.2.1
`
	if !hasOnlySBMDefaultDNS(defaultDNS + scopedDNS) {
		t.Fatal("Scoped DNS should coexist with the SBM default resolver")
	}
	if hasOnlySBMDefaultDNS(defaultDNS + "resolver #3\n  nameserver[0] : 192.0.2.1\n" + scopedDNS) {
		t.Fatal("SBM accepted an ordinary default fallback resolver")
	}
}
