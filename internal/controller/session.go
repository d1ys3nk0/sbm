package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

var errSessionCleanup = errors.New("session cleanup failed")
var errUplinkChanged = errors.New("physical uplink changed")

type verifiedNode struct {
	id, label string
}

func (c *controller) checkSessionServer(ctx context.Context, generation string, proxy proxyConfig, selection *sessionServers, h *healthCheck) (active, issue string, err error) {
	if selection != nil && selection.pin != "" {
		active, issue, err = selection.checkPinned(h)
	} else {
		active, err = c.watchNodes(generation, proxy, h)
		switch {
		case err != nil:
			issue = "Could not check automatic SBM server selection"
			h.Blocked = false
			if current, readErr := c.currentNode(proxy); readErr == nil {
				h.Blocked = current == unavailableNode
				if !h.Blocked {
					active = current
				}
			}
		case active == "":
			issue = "No healthy server found"
		}
	}
	if active != "" && err == nil && c.checkRoutes(ctx, h) != nil {
		issue = "Configured route check failed"
	}
	return active, issue, err
}

// runSession owns its child directly; no persisted PID is used to signal it.
func (c *controller) runSession(ctx context.Context, name string, state func(string), probe func(verifiedNode), control *serverControl) (retErr error) {
	state("connecting")
	if err := c.pendingSession(); err != nil {
		return errors.Join(errSessionCleanup, err)
	}
	processes := c.run(15*time.Second, "", "/usr/bin/pgrep", "-x", "sing-box")
	if processes.code != 1 {
		return errors.New("Another sing-box process is running or cannot be inspected")
	}
	path, err := c.sourcePath(name)
	if err != nil {
		return err
	}
	var profile savedProfile
	if err := c.readProfile(path, &profile); err != nil {
		return errors.New("Unknown or invalid profile")
	}
	policy := profile.Policy
	if c.configRoot != "" {
		policyPath, err := c.definitionPath("policies", c.policyName)
		if err != nil {
			return err
		}
		if err := readJSON(policyPath, &policy); err != nil {
			return err
		}
	}
	if err := c.updateGeoIP(ctx, true, policy, nil); err != nil {
		if _, journalErr := os.Lstat(c.path("geoip-activation.json")); journalErr == nil {
			return errors.Join(errSessionCleanup, err)
		}
		fmt.Fprintln(c.errOut, "SBM GeoIP startup check failed")
	}
	var base map[string]any
	if err := c.prepareSessionContext(ctx, name, false, &base); err != nil {
		return err
	}
	// A subscription refresh can replace the labels alongside the saved nodes.
	var display savedProfile
	_ = c.readProfile(path, &display)
	var cmd *exec.Cmd
	defer func() {
		if cmd != nil {
			err := writeJSON(c.path("session-recovery.json"), sessionRecovery{PID: cmd.Process.Pid})
			retErr = errors.Join(retErr, errSessionCleanup, errors.New("sing-box termination not confirmed"), err)
			return
		}
		if err := c.tailscale(false); err != nil {
			retErr = errors.Join(retErr, errSessionCleanup, err)
		}
		if retErr != nil && errors.Is(retErr, errSessionCleanup) {
			return
		}
		if err := c.locked(func() error {
			if err := os.Remove(c.path("active.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := os.Remove(c.path("session-recovery.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return syncDir(c.root)
		}); err != nil {
			retErr = errors.Join(retErr, errSessionCleanup, err)
		}
	}()
	if err := c.tailscale(true); err != nil {
		return err
	}
	generation, err := c.active()
	if err != nil {
		return err
	}
	proxy, err := c.proxyConfig(generation)
	if err != nil {
		return err
	}
	selection := &sessionServers{c: c, proxy: proxy, labels: display.Labels, control: control}
	var requests <-chan serverRequest
	if profile.Policy == nil && (c.configRoot == "" || profile.URL != "") {
		selection.path = c.path("server-selection-" + name + ".json")
		if selection.pin, err = readServerPin(selection.path); err != nil {
			return err
		}
		for _, id := range proxy.Nodes {
			selection.servers = append(selection.servers, *selection.describe(id))
		}
		if control != nil {
			requests = control.requests
		}
	}
	uplink, err := c.configuredUplink()
	if err != nil {
		return err
	}
	if uplink.Interface != "" {
		var generated struct {
			Outbounds []struct {
				Type   string `json:"type"`
				Server string `json:"server"`
				Bind   string `json:"bind_interface"`
			} `json:"outbounds"`
		}
		if err := readJSON(c.path(generation), &generated); err != nil {
			return err
		}
		for _, outbound := range generated.Outbounds {
			if (outbound.Type == "direct" || outbound.Server != "") && outbound.Bind != uplink.Interface {
				return errUplinkChanged
			}
		}
	}
	logPath := c.path("sing-box.log")
	if info, err := os.Lstat(logPath); err == nil {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != uint32(os.Geteuid()) || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return errors.New("Unsafe private sing-box log")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("Could not inspect private sing-box log")
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return errors.New("Could not open private sing-box log")
	}
	defer log.Close()
	manageResolver, err := macOSDNSConfigured(c.path(generation))
	if err != nil {
		return err
	}
	var resolver *resolverOverride
	var resolverExited <-chan struct{}
	var resolverCheck <-chan time.Time
	if manageResolver {
		open := c.openResolver
		if open == nil {
			open = c.openMacOSResolver
		}
		resolver, err = open(ctx)
		if err != nil {
			return err
		}
		defer resolver.close()
		resolverExited = resolver.done
		if resolver.check != nil {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			resolverCheck = ticker.C
		}
	}
	var exited chan error
	start := func(generation string) error {
		cmd = exec.Command(c.bin, "run", "-c", c.path(generation))
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			cmd = nil
			return errors.New("Could not start sing-box")
		}
		exited = make(chan error, 1)
		process, result := cmd, exited
		go func() { result <- process.Wait() }()
		if err := writeJSON(c.path("session-recovery.json"), sessionRecovery{PID: process.Process.Pid}); err != nil {
			return errors.New("Could not persist session recovery record")
		}
		return nil
	}
	stop := func() error {
		if cmd == nil {
			return nil
		}
		if err := stopOwnedChild(cmd.Process, exited, 5*time.Second, 5*time.Second); err != nil {
			return err
		}
		cmd = nil
		return nil
	}
	defer func() {
		if err := stop(); err != nil {
			retErr = errors.Join(retErr, errSessionCleanup, err)
		}
	}()
	if err := start(generation); err != nil {
		return err
	}
	// Finish checks through the same status and notification path for timer
	// checks, manual changes and GeoIP activation.
	var history diagnostics
	begin := func(trigger string) *healthCheck {
		if control != nil {
			previous := *control.snapshot.Load()
			previous.Checking = true
			control.snapshot.Store(&previous)
		}
		return &healthCheck{Trigger: trigger, started: time.Now()}
	}
	report := func(h *healthCheck, active, issue string, err error) bool {
		healthy := active != "" && issue == "" && err == nil
		h.Completed = c.now()
		h.Duration = time.Since(h.started).Milliseconds()
		for i, a := range h.Attempts {
			h.Attempts[i].Server = *selection.describe(a.Server.ID)
		}
		if h.Reason == "" {
			h.Reason = issue
		}
		history.LastCheck = h
		if healthy {
			history.LastHealthy = &healthyServer{Server: *selection.describe(active), At: h.Completed}
		}
		selection.publish(active, issue, history)
		if healthy {
			state("healthy")
			label := display.Labels[active]
			if label == "" {
				label = active
			}
			probe(verifiedNode{id: active, label: label})
		} else {
			state("unhealthy")
			probe(verifiedNode{})
			if err != nil {
				fmt.Fprintln(c.errOut, "SBM health check failed")
			}
		}
		return healthy
	}
	check := func(h *healthCheck) (bool, error) {
		active, issue, err := c.checkSessionServer(ctx, generation, proxy, selection, h)
		return report(h, active, issue, err), err
	}
	activate := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		state("connecting")
		selection.publish("", "", diagnostics{LastHealthy: history.LastHealthy})
		if err := stop(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := start(generation); err != nil {
			return err
		}
		state("running")
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) && ctx.Err() == nil {
			healthy, err := check(begin("geoip"))
			if healthy {
				return nil
			}
			if errors.Is(err, errServerSelectionUncertain) {
				return err
			}
			if !pause(ctx, time.Second) {
				break
			}
		}
		state("unhealthy")
		return errors.New("Could not verify GeoIP activation")
	}
	update := func(scheduled bool) error {
		return c.updateGeoIP(ctx, scheduled, policy, activate)
	}

	var overrideRequests <-chan routeOverrideRequest
	if control != nil {
		overrideRequests = control.overrides
	}
	state("running")
	selection.publish("", "", history)
	trigger := "startup"
	ticker := time.NewTimer(0)
	defer ticker.Stop()
	geoipTicker := time.NewTicker(time.Hour)
	defer geoipTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-resolverExited:
			return errors.New("macOS DNS override session ended")
		case <-resolverCheck:
			if err := resolver.check(); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		case err := <-exited:
			cmd = nil
			return fmt.Errorf("sing-box stopped unexpectedly: %v", err)
		case request := <-requests:
			previous := control.snapshot.Load()
			h := begin("selection")
			err := ctx.Err()
			if err == nil {
				err = selection.selectServer(ctx, request.id, h)
			}
			if err == nil {
				if request.id == autoServer {
					// Returning to Auto succeeds once saved, even if its first
					// health check cannot find a usable server.
					check(h)
				} else {
					issue := ""
					if c.checkRoutes(ctx, h) != nil {
						issue = "Configured route check failed"
					}
					report(h, request.id, issue, nil)
				}
				trigger = "periodic"
				ticker.Reset(30 * time.Second)
			} else {
				control.snapshot.Store(previous)
			}
			request.reply <- serverResponse{status: &control.snapshot.Load().ServerStatus, err: err}
			if errors.Is(err, errServerSelectionUncertain) {
				return err
			}
		case request := <-overrideRequests:
			var previousNode string
			switchGeneration := func(restartCtx context.Context, next string) error {
				if previousNode == "" {
					if next == generation {
						// The attempted update stopped before touching the child.
						return nil
					}
					var err error
					previousNode, err = c.currentNode(proxy)
					if err != nil {
						return err
					}
					state("connecting")
				}
				if err := stop(); err != nil {
					return err
				}
				if err := start(next); err != nil {
					return err
				}
				readyCtx, cancel := context.WithTimeout(restartCtx, 8*time.Second)
				defer cancel()
				for readyCtx.Err() == nil {
					select {
					case <-exited:
						cmd = nil
						return errors.New("sing-box exited during route activation")
					default:
					}
					if current, err := c.currentNode(proxy); err == nil {
						if current == previousNode && c.routeInboundsReady(manageResolver) {
							return nil
						}
						if current != previousNode {
							if err := c.selectNode(proxy.Secret, proxy.Traffic, previousNode); err != nil {
								return err
							}
						}
					}
					pause(readyCtx, 100*time.Millisecond)
				}
				return errors.New("Could not verify the restarted sing-box session")
			}
			next, err := c.editActiveRouteOverrides(ctx, name, generation, base, request.edit, switchGeneration)
			if next != "" {
				generation = next
			}
			if previousNode != "" && !errors.Is(err, errRouteOverrideRestore) {
				selection.publish("", "", diagnostics{LastHealthy: history.LastHealthy})
				trigger = "route-override"
				state("running")
				ticker.Reset(0)
			}
			request.reply <- routeOverrideResponse{changed: next != "", err: err}
			if errors.Is(err, errRouteOverrideRestore) {
				return errors.Join(errSessionCleanup, err)
			}
		case reply := <-c.geoipUpdates:
			err := update(false)
			reply <- err
			if err != nil {
				if _, journalErr := os.Lstat(c.path("geoip-activation.json")); journalErr == nil {
					return errors.Join(errSessionCleanup, err)
				}
				if errors.Is(err, errServerSelectionUncertain) {
					return err
				}
			}
		case <-geoipTicker.C:
			if err := update(true); err != nil {
				fmt.Fprintln(c.errOut, "SBM GeoIP scheduled update failed")
				if _, journalErr := os.Lstat(c.path("geoip-activation.json")); journalErr == nil {
					return errors.Join(errSessionCleanup, err)
				}
				if errors.Is(err, errServerSelectionUncertain) {
					return err
				}
			}
		case <-ticker.C:
			current, err := c.configuredUplink()
			if err != nil || current != uplink {
				return errUplinkChanged
			}
			if _, err := check(begin(trigger)); errors.Is(err, errServerSelectionUncertain) {
				return err
			}
			trigger = "periodic"
			ticker.Reset(30 * time.Second)
		}
	}
}
