package controller

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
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
	checking := make(chan struct{})
	c.openResolver = func(ctx context.Context) (*resolverOverride, error) {
		close(attached)
		return &resolverOverride{
			check: func() error {
				close(checking)
				<-ctx.Done()
				return ctx.Err()
			},
			close: func() { close(detached) },
		}, nil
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
	select {
	case <-checking:
	case err := <-done:
		t.Fatalf("session exited before resolver check: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("session did not check its resolver")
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
  port : 1053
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
	for _, port := range []string{"", "port : 53"} {
		if hasOnlySBMDefaultDNS(strings.Replace(defaultDNS, "port : 1053", port, 1)) {
			t.Errorf("accepted wrong loopback port %q", port)
		}
	}
	if hasOnlySBMDefaultDNS(defaultDNS + "resolver #3\n  nameserver[0] : 192.0.2.1\n" + scopedDNS) {
		t.Fatal("SBM accepted an ordinary default fallback resolver")
	}
}

func TestMacOSDNSRecovery(t *testing.T) {
	const service = "11111111-1111-1111-1111-111111111111"
	const key = "Setup:/Network/Service/" + service + "/DNS"
	const registered = `<dictionary> {
  ServerAddresses : <array> {
    0 : 127.0.0.1
  }
  ServerPort : 1053
}`
	const active = "resolver #1\n nameserver[0] : 127.0.0.1\n port : 1053\n"
	for _, tc := range []struct {
		name    string
		wantAdd bool
		wantErr string
		elapsed time.Duration
	}{
		{"active", false, "", 0},
		{"startup existing", false, "already has", 0},
		{"startup automatic", true, "", 400 * time.Millisecond},
		{"service unavailable briefly", false, "", 400 * time.Millisecond},
		{"selection lag", false, "", 400 * time.Millisecond},
		{"registration lost", true, "", 400 * time.Millisecond},
		{"service changed", false, "primary macOS network service changed", 0},
		{"manual DNS", false, "conflicting", 0},
		{"persistent fallback", false, "timed out", 5 * time.Second},
		{"unreadable", false, "timed out", 5 * time.Second},
		{"stalled command", false, "timed out", 5 * time.Second},
		{"stop", false, "canceled", 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.name == "stop" {
					time.AfterFunc(100*time.Millisecond, cancel)
				}
				start := time.Now()
				var writes strings.Builder
				c := &controller{errOut: io.Discard}
				c.runCommand = func(ctx context.Context, input, exe string, args ...string) result {
					early := time.Since(start) < 400*time.Millisecond
					switch input {
					case "show State:/Network/Global/IPv4\n":
						switch tc.name {
						case "service changed":
							return result{stdout: "PrimaryService : 22222222-2222-2222-2222-222222222222"}
						case "service unavailable briefly", "stop":
							if early {
								return result{stdout: "No such key"}
							}
						case "unreadable":
							return result{code: 1}
						case "stalled command":
							<-ctx.Done()
							return result{code: 1}
						}
						return result{stdout: "PrimaryService : " + service}
					case "show " + key + "\n":
						if (tc.name == "registration lost" || tc.name == "startup automatic") && writes.Len() == 0 {
							return result{stdout: "  No such key\n"}
						}
						if tc.name == "manual DNS" {
							return result{stdout: strings.Replace(registered, "127.0.0.1", "192.0.2.1", 1)}
						}
						return result{stdout: registered}
					case "":
						if exe != scutil || len(args) != 1 || args[0] != "--dns" {
							t.Fatalf("unexpected resolver query %s %v", exe, args)
						}
						if tc.name == "persistent fallback" || early && tc.name != "active" {
							return result{stdout: "resolver #1\n nameserver[0] : 192.0.2.1\n"}
						}
						return result{stdout: active}
					default:
						t.Fatalf("unexpected command %q", input)
						return result{}
					}
				}
				err := c.ensureResolver(ctx, service, &writes, strings.HasPrefix(tc.name, "startup"))
				if (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) || time.Since(start) != tc.elapsed {
					t.Fatalf("after %v: %v, want %v and %q", time.Since(start), err, tc.elapsed, tc.wantErr)
				}
				want := ""
				if tc.wantAdd {
					want = "d.init\nd.add ServerAddresses * 127.0.0.1\nd.add ServerPort # 1053\nadd " + key + " temporary\n"
				}
				if writes.String() != want {
					t.Fatalf("unexpected scutil writes: %q", writes.String())
				}
			})
		})
	}
}
