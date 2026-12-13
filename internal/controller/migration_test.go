package controller

import (
	"context"
	"errors"
	"net"
	"os"
	"time"

	"github.com/d1ys3nk0/sbm/internal/inputs"
	"path/filepath"
	"testing"
)

func TestMigrationPreservesLegacySubscriptionAndRules(t *testing.T) {
	c := testController(t)
	if err := os.Chmod(c.root, 0700); err != nil {
		t.Fatal(err)
	}
	c.configRoot = filepath.Join(t.TempDir(), "etc")
	policy := map[string]any{
		"outbounds": []any{map[string]any{"type": "selector", "tag": "proxy", "outbounds": []string{"old"}}},
		"route":     map[string]any{"final": "proxy"},
	}
	if err := writeJSON(c.path("policy.json"), policy); err != nil {
		t.Fatal(err)
	}
	old := savedProfile{}
	old.URL = "https://example.invalid/private"
	old.Nodes = []map[string]any{{"tag": "one", "type": "socks", "server": "example.invalid"}}
	if err := writeJSON(c.path("profiles/main.json"), old); err != nil {
		t.Fatal(err)
	}
	i := installation{dataDir: c.root, configDir: c.configRoot, migrationFrom: "main", migrationTo: "ss"}
	for _, dry := range []bool{true, false, false} {
		if err := i.migrate(dry); err != nil {
			t.Fatal(err)
		}
		if dry {
			if _, err := os.Lstat(c.configRoot); !os.IsNotExist(err) {
				t.Fatal("preview created configuration")
			}
		}
	}
	var migrated savedProfile
	if err := c.readProfile(c.configPath("profiles/ss.json"), &migrated); err != nil || migrated.URL != old.URL {
		t.Fatal("migration lost subscription", err)
	}
	var converted map[string]any
	if err := readJSON(c.configPath("policies/except-ru.json"), &converted); err != nil || object(converted["route"])["final"] != "proxy" {
		t.Fatal("migration lost policy", err)
	}
	var backup savedProfile
	if err := readJSON(c.path("profiles/main.json"), &backup); err != nil || backup.URL != old.URL {
		t.Fatal("migration lost legacy source", err)
	}
}

func TestInstallMigrationRollsBackFailedStartupAndRetries(t *testing.T) {
	for _, failure := range []string{"registration", "readiness"} {
		t.Run(failure, func(t *testing.T) { testInstallMigrationRollback(t, failure) })
	}
}

func testInstallMigrationRollback(t *testing.T, failure string) {
	i, _ := installerFixture(t)
	root, err := os.MkdirTemp("/tmp", "sbm-migrate-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	i.dataDir = root
	ctx := t.Context()
	if err := i.install(ctx, false); err != nil {
		t.Fatal(err)
	}
	i.configDir = filepath.Join(filepath.Dir(i.source), "etc")
	i.migrationFrom, i.migrationTo = "main", "renamed"
	if err := os.WriteFile(i.singbox, []byte("#!/bin/sh\ncase \"$3\" in \"$STATE_ROOT\"/*) exit 1 ;; esac\ntest \"$1\" = check && test -s \"$3\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	customBin := i.singbox
	i.singbox = filepath.Join(filepath.Dir(customBin), "missing-default")
	if err := os.Mkdir(i.configDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STATE_ROOT", i.dataDir)
	state := func(path string) string { return filepath.Join(i.dataDir, path) }
	for path, content := range map[string]any{
		"policy.json": map[string]any{"outbounds": []any{map[string]any{"type": "selector", "tag": "proxy"}}},
		"profiles/main.json": savedProfile{Snapshot: inputs.Snapshot{
			URL: "https://example.invalid/private", Nodes: []map[string]any{{"tag": "one", "type": "socks", "server": "example.invalid"}},
		}},
		"sing-box-bin.json": customBin,
		"desired.json":      preferences{pair: pair{Profile: "main"}},
	} {
		if err := writeJSON(state(path), content); err != nil {
			t.Fatal(err)
		}
	}
	if err := i.install(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(i.source, []byte("upgraded executable"), 0755); err != nil {
		t.Fatal(err)
	}
	// Leave a responsive old socket behind. Its replies cannot prove that
	// the newly registered service has started.
	stale, err := net.Listen("unix", state("control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	defer stale.Close()
	go func() {
		for {
			conn, err := stale.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("{\"state\":\"stopped\"}\n"))
			conn.Close()
		}
	}()
	daemonCtx, stopDaemon := context.WithCancel(ctx)
	defer stopDaemon()
	daemonDone := make(chan error, 1)
	starts := 0
	i.service = func(_ context.Context, action, _ string) error {
		if action == "start" {
			starts++
			switch {
			case starts == 1 && failure == "registration":
				return errors.New("injected startup failure")
			case starts == 3:
				for _, name := range []string{"control.lock", "session.lock"} {
					file, err := lockFile(ctx, state(name), false)
					if err == nil {
						file.Close()
						t.Errorf("installer released %s before readiness", name)
					}
				}
				c := &controller{root: root, configRoot: i.configDir, now: time.Now}
				go func() { daemonDone <- serveDaemonAtRoot(daemonCtx, c) }()
			}
		}
		return nil
	}
	failureCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := i.install(failureCtx, false); err == nil {
		t.Fatal("installer swallowed startup failure")
	}
	if _, err := os.Lstat(state("configuration-migrated.json")); !os.IsNotExist(err) {
		t.Fatal("failed upgrade left migration marker", err)
	}
	saved, err := readPreferences(i.dataDir)
	if err != nil || saved.Profile != "main" || saved.Policy != "" || saved.Autostart {
		t.Fatal("failed upgrade changed preferences", err)
	}
	binary, err := os.ReadFile(i.binary())
	if err != nil || string(binary) != "test executable\n" || starts != 2 {
		t.Fatal("failed upgrade did not restore previous service", err)
	}
	err = i.install(ctx, false)
	stopDaemon()
	if daemonErr := <-daemonDone; daemonErr != nil {
		t.Fatal(daemonErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	saved, err = readPreferences(i.dataDir)
	if err != nil || saved.Profile != "renamed" || saved.Policy != "except-ru" || saved.Autostart {
		t.Fatal("retry did not migrate remembered pair", err)
	}
}

func TestMigrationRetriesInterruptedPublish(t *testing.T) {
	c := testController(t)
	i := installation{dataDir: c.root, configDir: filepath.Join(t.TempDir(), "etc")}
	if err := os.Mkdir(i.configDir, 0700); err != nil {
		t.Fatal(err)
	}
	policy := map[string]any{"outbounds": []any{map[string]any{"type": "selector", "tag": "proxy"}}}
	for _, path := range []string{c.path("policy.json"), filepath.Join(i.configDir, "policies/.sbm-interrupted/value")} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(path, policy); err != nil {
			t.Fatal(err)
		}
	}
	staging := filepath.Join(i.configDir, "policies/.sbm-interrupted/value")
	dest := filepath.Join(i.configDir, "policies/except-ru.json")
	if err := os.Link(staging, dest); err != nil {
		t.Fatal(err)
	}
	if err := i.migrate(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staging); err != nil {
		t.Fatal("preview changed staging", err)
	}
	if err := i.migrate(false); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := readJSON(dest, &got); err != nil {
		t.Fatal(err)
	}
}

func TestInstallDryRunResumesBeforeCustomBinaryPathIsCopied(t *testing.T) {
	i, _ := installerFixture(t)
	custom := i.singbox
	i.singbox = filepath.Join(filepath.Dir(custom), "missing-default")
	i.configDir = filepath.Join(filepath.Dir(custom), "etc")
	for _, dir := range []string{i.configDir, i.dataDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	const setting = "sing-box-bin.json"
	if err := writeJSON(filepath.Join(i.dataDir, setting), custom); err != nil {
		t.Fatal(err)
	}
	if _, err := i.installResult(t.Context(), true); err != nil {
		t.Fatal("preview could not resume with legacy custom binary", err)
	}
	if _, err := os.Lstat(filepath.Join(i.configDir, setting)); !os.IsNotExist(err) {
		t.Fatal("preview published the custom binary path", err)
	}
	if err := writeJSON(filepath.Join(i.dataDir, "configuration-migrated.json"), migrationNaming{}); err != nil {
		t.Fatal(err)
	}
	if _, err := i.installResult(t.Context(), true); err == nil {
		t.Fatal("completed migration reused a removed legacy binary setting")
	}
}
