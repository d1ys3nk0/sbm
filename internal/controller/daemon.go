package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/d1ys3nk0/sbm/internal/desktopnotify"
)

type Request struct {
	Action        string        `json:"action"`
	Policy        string        `json:"policy,omitempty"`
	Profile       string        `json:"profile,omitempty"`
	ServerID      string        `json:"server_id,omitempty"`
	RouteOverride *overrideEdit `json:"route_override,omitempty"`
}

type Status struct {
	diagnostics
	Policy, SavedPolicy, LastProfile, LastPolicy string
	State                                        string `json:"state"`
	Profile                                      string `json:"profile,omitempty"`
	SavedProfile                                 string `json:"saved_profile,omitempty"`
	Error                                        string `json:"error,omitempty"`
	Health                                       string `json:"-"`
	OverrideChanged                              *bool
	*ServerStatus
	Servers []server
}

func (s *Status) setPreferences(saved preferences) {
	s.LastProfile, s.LastPolicy = saved.Profile, saved.Policy
	s.SavedProfile, s.SavedPolicy = "", ""
	if saved.Autostart {
		s.SavedProfile, s.SavedPolicy = saved.Profile, saved.Policy
	}
}

func (s Status) MarshalJSON() ([]byte, error) {
	state := "stopped"
	switch s.State {
	case "waiting-network", "connecting":
		state = "starting"
	case "connected", "running":
		state = "running"
	case "reconnecting", "profile-unavailable":
		state = "recovering"
	case "failed", "authentication-required":
		state = "failed"
	case "stopping":
		state = "stopping"
	}
	mode := ""
	if s.SavedProfile != "" {
		mode = "background"
	} else if s.Profile != "" && state != "stopped" {
		mode = "foreground"
	}
	message := s.Error
	if message == "" && s.State == "authentication-required" {
		message = "authentication required"
	} else if message == "" && s.State == "failed" {
		message = "session failed; check private logs"
	}
	health := s.Health
	if health == "" {
		health = "unknown"
	}
	return json.Marshal(struct {
		diagnostics
		State           string            `json:"state"`
		Mode            string            `json:"mode"`
		Profile         string            `json:"profile"`
		Policy          string            `json:"policy"`
		DesiredPolicy   string            `json:"desired_policy"`
		LastProfile     string            `json:"last_profile"`
		LastPolicy      string            `json:"last_policy"`
		DesiredProfile  string            `json:"desired_profile"`
		Health          string            `json:"health"`
		Error           string            `json:"error"`
		Details         map[string]string `json:"details"`
		OverrideChanged *bool             `json:"override_changed,omitempty"`
		*ServerStatus
		Servers []server `json:"servers,omitempty"`
	}{s.diagnostics, state, mode, s.Profile, s.Policy, s.SavedPolicy, s.LastProfile, s.LastPolicy, s.SavedProfile, health, message, map[string]string{"stage": s.State}, s.OverrideChanged, s.ServerStatus, s.Servers})
}

type sessionProfile struct{ Name string }

type runner func(context.Context, sessionProfile, func(string), func(verifiedNode)) error

type daemon struct {
	ctx                context.Context
	root               string
	controller         *controller
	replacePreferences func(string, any) (bool, error)
	run                runner
	load               func(string) (sessionProfile, error)
	notify             func(string)
	control            sync.Mutex
	mu                 sync.Mutex
	status             Status
	cancel             context.CancelFunc
	done               chan struct{}
	session            *os.File
	foreground         bool
	servers            *serverControl
}

func (d *daemon) loadProfile(name string) (sessionProfile, error) {
	if d.load != nil {
		return d.load(name)
	}
	path, err := d.controller.sourcePath(name)
	if err != nil {
		return sessionProfile{}, err
	}
	var profile savedProfile
	if err := d.controller.readProfile(path, &profile); err != nil || len(profile.Nodes) == 0 && profile.URL == "" {
		return sessionProfile{}, errors.New("Unknown or invalid profile")
	}
	return sessionProfile{Name: name}, nil
}

func (d *daemon) snapshot() Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	status := d.status
	if d.servers != nil {
		if snapshot := d.servers.snapshot.Load(); snapshot != nil {
			status.ServerStatus = &snapshot.ServerStatus
			status.Health = snapshot.health
			status.diagnostics = snapshot.diagnostics
		}
	}
	return status
}

func (d *daemon) setState(state string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if state == "healthy" || state == "unhealthy" {
		d.status.Health = state
		return
	}
	d.status.State = state
	if state != "running" {
		d.status.Health = "unknown"
	}
	if state == "connecting" {
		d.status.Error = ""
	}
}

func (d *daemon) stopWorker() error {
	if d.cancel != nil {
		d.cancel()
		<-d.done
		d.cancel = nil
		d.mu.Lock()
		failed := d.status.Error == "network recovery failed; check private logs"
		d.mu.Unlock()
		if failed {
			return errors.New("network recovery failed; check private logs")
		}
	}
	d.mu.Lock()
	d.status.Profile, d.status.Policy = "", ""
	d.status.State = "stopped"
	d.status.Error = ""
	d.mu.Unlock()
	return nil
}

func (d *daemon) launch(name string, persistent bool, policies ...string) <-chan struct{} {
	policy := ""
	if len(policies) > 0 {
		policy = policies[0]
	}
	ctx, cancel := context.WithCancel(d.ctx)
	done := make(chan struct{})
	d.cancel, d.done = cancel, done
	d.mu.Lock()
	d.status.Profile, d.status.Policy = name, policy
	d.status.State = "waiting-network"
	d.mu.Unlock()
	session := d.session
	d.session = nil
	go func() {
		defer close(done)
		if session != nil {
			defer session.Close()
		}
		notifications := sessionNotifications{profile: name, notify: d.notify}
		cleanupFailed := false
		defer func() {
			if ctx.Err() != nil && !cleanupFailed {
				notifications.disconnect()
			}
		}()
		delay := 5 * time.Second
		for ctx.Err() == nil {
			profile, err := d.loadProfile(name)
			if err != nil {
				d.setState("profile-unavailable")
				if !persistent || !pause(ctx, delay) {
					return
				}
				delay = min(delay*2, 5*time.Minute)
				continue
			}
			reportState := func(state string) {
				if state == "connected" {
					delay = 5 * time.Second
				}
				d.setState(state)
			}
			reportNode := func(node verifiedNode) {
				if ctx.Err() == nil {
					notifications.observe(node)
				}
			}
			if d.run != nil {
				err = d.run(ctx, profile, reportState, reportNode)
			} else {
				control := &serverControl{requests: make(chan serverRequest), overrides: make(chan routeOverrideRequest), done: make(chan struct{})}
				d.mu.Lock()
				d.servers = control
				d.mu.Unlock()
				sessionController := *d.controller
				sessionController.policyName = policy
				err = sessionController.runSession(ctx, profile.Name, reportState, reportNode, control)
				d.mu.Lock()
				d.servers = nil
				close(control.done)
				d.mu.Unlock()
			}
			cleanupFailed = errors.Is(err, errSessionCleanup)
			if ctx.Err() != nil {
				if cleanupFailed {
					notifications.observe(verifiedNode{})
					d.mu.Lock()
					d.status.State = "failed"
					d.status.Error = "network recovery failed; check private logs"
					d.mu.Unlock()
					fmt.Fprintln(os.Stderr, "sbm:", err)
				} else {
					d.setState("stopped")
				}
				return
			}
			notifications.observe(verifiedNode{})
			if cleanupFailed {
				d.mu.Lock()
				d.status.State = "failed"
				d.status.Error = "network recovery failed; check private logs"
				d.mu.Unlock()
				return
			}
			if err == nil {
				d.setState("stopped")
			} else {
				d.mu.Lock()
				d.status.State = "failed"
				if errors.Is(err, errSessionCleanup) {
					d.status.Error = "network recovery failed; check private logs"
				}
				d.mu.Unlock()
				fmt.Fprintln(os.Stderr, "sbm:", err)
			}
			if (!persistent && !errors.Is(err, errUplinkChanged)) || !pause(ctx, delay) {
				return
			}
			delay = min(delay*2, 5*time.Minute)
		}
	}()
	return done
}

func (d *daemon) handle(req Request) (Status, <-chan struct{}, error) {
	if req.Action == "status" {
		return d.snapshot(), nil, nil
	}
	if req.Action == "update-geoip" {
		return d.updateGeoIP()
	}
	if req.Action == "servers" || req.Action == "select" {
		status, err := d.handleServers(req)
		return status, nil, err
	}
	d.control.Lock()
	defer d.control.Unlock()
	if d.ctx.Err() != nil {
		return Status{}, nil, d.ctx.Err()
	}
	current := d.snapshot()
	if req.Action == "route-override" {
		changed, err := d.handleRouteOverride(req.RouteOverride)
		return Status{OverrideChanged: &changed}, nil, err
	}

	composable := d.controller != nil && d.controller.configRoot != ""
	var saved preferences
	if composable {
		var err error
		saved, err = readPreferences(d.root)
		if err != nil {
			return Status{}, nil, err
		}
		if req.Action == "start" || req.Action == "run" || req.Action == "toggle" {
			selected := (pair{Profile: req.Profile, Policy: req.Policy}).withDefaults(saved.pair)
			if !namePattern.MatchString(selected.Profile) || !namePattern.MatchString(selected.Policy) {
				return Status{}, nil, ErrUsage
			}
			req.Profile, req.Policy = selected.Profile, selected.Policy
		}
	}

	if d.foreground && (req.Action == "start" || req.Action == "toggle" && (current.Profile == "" || current.State == "stopped" || current.State == "failed" || current.State == "authentication-required")) {
		return Status{}, nil, fmt.Errorf("foreground session is ending; retry the command")
	}
	switch req.Action {
	case "toggle":
		if !namePattern.MatchString(req.Profile) {
			return Status{}, nil, fmt.Errorf("invalid profile name")
		}
		if current.SavedProfile != "" || (current.Profile != "" && current.State != "stopped" && current.State != "failed" && current.State != "authentication-required") {
			if current.SavedProfile != "" && (current.SavedProfile != req.Profile || current.SavedPolicy != req.Policy) || current.Profile != "" && (current.Profile != req.Profile || current.Policy != req.Policy) {
				return Status{}, nil, fmt.Errorf("stop the existing session before changing the selected profile or policy")
			}
			req.Action = "stop"
		} else {
			req.Action = "start"
		}
	case "start", "stop", "run":
	default:
		return Status{}, nil, fmt.Errorf("unsupported command")
	}
	if req.Action != "stop" {
		if _, err := d.loadProfile(req.Profile); err != nil {
			return Status{}, nil, err
		}
	}
	if req.Action == "run" && (current.SavedProfile != "" || (current.Profile != "" && current.State != "stopped" && current.State != "failed" && current.State != "authentication-required")) {
		return Status{}, nil, fmt.Errorf("stop the existing session before foreground run")
	}
	if req.Action == "start" {
		if current.SavedProfile != "" && (current.SavedProfile != req.Profile || current.SavedPolicy != req.Policy) || current.Profile != "" && (current.Profile != req.Profile || current.Policy != req.Policy) && current.State != "stopped" {
			return Status{}, nil, fmt.Errorf("stop the existing session before changing the selected profile or policy")
		}
		if current.SavedProfile == req.Profile && current.SavedPolicy == req.Policy && current.State != "failed" && current.State != "authentication-required" && current.State != "stopped" {
			return current, nil, nil
		}
		if current.SavedProfile == "" && current.Profile != "" && current.State != "stopped" && current.State != "failed" && current.State != "authentication-required" {
			return Status{}, nil, fmt.Errorf("stop the foreground session before starting in the background")
		}
	}
	if composable && req.Action != "stop" {
		c := *d.controller
		c.policyName = req.Policy
		c.out = io.Discard
		if err := c.validatePair(d.ctx, req.Profile, true); err != nil {
			return Status{}, nil, err
		}
	}

	if req.Action == "start" || req.Action == "run" {
		if d.controller != nil {
			if err := d.controller.pendingSession(); err != nil {
				return Status{}, nil, err
			}
		}
		// A finished worker can still have a cancel function until it is reaped.
		if err := d.stopWorker(); err != nil {
			return Status{}, nil, err
		}
		session, err := lockSession(d.ctx, d.root)
		if err != nil {
			return Status{}, nil, err
		}
		d.session = session
	}
	if composable || req.Action != "run" {
		if req.Action == "start" || req.Action == "run" {
			saved.pair = pair{Profile: req.Profile, Policy: req.Policy}
		}
		saved.Autostart = req.Action == "start"
		replace := d.replacePreferences
		if replace == nil {
			replace = replaceJSON
		}
		replaced, err := replace(filepath.Join(d.root, "desired.json"), saved)
		if err != nil && !replaced {
			if d.session != nil {
				d.session.Close()
				d.session = nil
			}
			return Status{}, nil, fmt.Errorf("cannot save connection state")
		}
		// Once the rename is visible, the daemon must honor the same intent
		// a subsequent daemon will read, even if directory sync failed.
		if err != nil && d.controller != nil {
			fmt.Fprintln(d.controller.errOut, "Connection state was saved but could not be synced")
		}
		d.mu.Lock()
		d.status.setPreferences(saved)
		d.mu.Unlock()
	}
	if err := d.stopWorker(); err != nil {
		if d.session != nil {
			d.session.Close()
			d.session = nil
		}
		return Status{}, nil, err
	}
	if req.Action == "stop" {
		if d.controller != nil {
			if err := d.controller.recoverStopped(); err != nil {
				return Status{}, nil, err
			}
		}
		return d.snapshot(), nil, nil
	}
	done := d.launch(req.Profile, req.Action == "start", req.Policy)
	return d.snapshot(), done, nil
}

func (d *daemon) serve(conn net.Conn) {
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var req Request
	if err := json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&req); err != nil {
		return
	}
	if req.Action == "run" {
		_ = json.NewEncoder(conn).Encode(Status{Error: "run must execute in the foreground"})
		return
	}
	conn.SetReadDeadline(time.Time{})
	if d.controller != nil && d.controller.configRoot != "" {
		switch req.Action {
		case "start-pair":
			req.Action = "start"
		case "toggle-pair":
			req.Action = "toggle"
		case "start", "toggle":
			_ = json.NewEncoder(conn).Encode(Status{Error: "this service requires an SBM client that supports profile and policy pairs"})
			return
		}
	}
	status, _, err := d.handle(req)
	if err != nil {
		status.Error = err.Error()
	}
	_ = json.NewEncoder(conn).Encode(status)
}

func serveDaemon(ctx context.Context, c *controller) error {
	if err := CheckRoot(c.root); err != nil {
		return err
	}
	return serveDaemonAtRoot(ctx, c)
}

func serveDaemonAtRoot(ctx context.Context, c *controller) error {
	root := c.root
	if _, err := c.definitionDir("profiles"); err != nil {
		return err
	}
	lock, err := lockFile(ctx, filepath.Join(root, "daemon.lock"), false)
	if err != nil {
		return err
	}
	defer lock.Close()
	// During replacement the installer holds both locks and waits for a
	// serving socket. Its activation lock delegates only stopped startup.
	activation, err := lockFile(ctx, c.path(activationLock), false)
	delegated := errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
	if err != nil && !delegated {
		return err
	}
	releaseControl := func() {}
	if !delegated {
		activation.Close()
		control, err := lockFile(ctx, c.path("control.lock"), true)
		if err != nil {
			return err
		}
		releaseControl = func() { control.Close() }
		defer releaseControl()
	}
	saved, err := readPreferences(root)
	if err != nil {
		return err
	}
	if delegated && saved.Autostart {
		return errors.New("replacement SBM service requires a stopped session")
	}
	socket := filepath.Join(root, "control.sock")
	if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
		return err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(socket, 0600); err != nil {
		return err
	}
	notifications := desktopnotify.New()
	defer notifications.Close()
	d := daemon{ctx: ctx, root: root, controller: c, notify: notifications.Notify, status: Status{State: "stopped"}}
	d.status.setPreferences(saved)
	if saved.Autostart {
		if err := d.resumeBackground(saved.Profile, saved.Policy); err != nil {
			fmt.Fprintln(os.Stderr, "sbm: could not recover saved session:", err)
			d.mu.Lock()
			d.status.State = "failed"
			d.status.Error = "network recovery failed; check private logs"
			d.mu.Unlock()
		}
	} else if delegated {
		d.recoverDaemonStopped()
	} else if session, err := lockSession(ctx, root); err == nil {
		d.recoverDaemonStopped()
		session.Close()
	}
	releaseControl()
	go c.scheduleIdleGeoIP(ctx)
	go func() {
		<-ctx.Done()
		listener.Close()
	}()
	for {
		conn, err := listener.Accept()
		if err != nil {
			d.control.Lock()
			d.stopWorker()
			d.control.Unlock()
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go d.serve(conn)
	}
}

func (d *daemon) recoverDaemonStopped() {
	err := d.controller.recoverStopped()
	if err == nil {
		err = d.controller.tailscale(false)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "sbm: could not clean stale network state:", err)
		d.status.State = "failed"
		d.status.Error = "network recovery failed; check private logs"
	}
}

// Foreground runs a session in this process. The caller holds the control lock
// until ready receives a result, preventing commands from missing the socket.
func foreground(ctx context.Context, c *controller, name string, ready chan<- error, policies ...string) error {
	root := c.root
	if err := CheckRoot(root); err != nil {
		ready <- err
		return err
	}
	if _, err := c.definitionDir("profiles"); err != nil {
		ready <- err
		return err
	}
	notifications := desktopnotify.New()
	defer notifications.Close()
	d := &daemon{ctx: ctx, root: root, controller: c, notify: notifications.Notify, status: Status{State: "stopped"}, foreground: true}
	return foregroundSession(ctx, d, name, ready, policies...)
}

func foregroundSession(ctx context.Context, d *daemon, name string, ready chan<- error, policies ...string) error {
	root := d.root
	saved, err := readIntent(root)
	if err != nil {
		ready <- err
		return err
	}
	if saved != "" {
		err = fmt.Errorf("stop the background session before foreground run")
		ready <- err
		return err
	}
	req := Request{Action: "run", Profile: name}
	if len(policies) > 0 {
		req.Policy = policies[0]
	}
	_, done, err := d.handle(req)
	if err != nil {
		ready <- err
		return err
	}
	socket := filepath.Join(root, "foreground.sock")
	if err = os.Remove(socket); err != nil && !os.IsNotExist(err) {
		d.stopWorker()
		ready <- err
		return err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		d.stopWorker()
		ready <- err
		return err
	}
	defer listener.Close()
	defer os.Remove(socket)
	if err := os.Chmod(socket, 0600); err != nil {
		d.stopWorker()
		ready <- err
		return err
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go d.serve(conn)
		}
	}()
	ready <- nil
	select {
	case <-ctx.Done():
		d.control.Lock()
		d.stopWorker()
		d.control.Unlock()
		return ctx.Err()
	case <-done:
		switch d.snapshot().State {
		case "failed", "authentication-required", "profile-unavailable":
			return fmt.Errorf("foreground session failed; check private logs")
		}
		return nil
	}
}

func pause(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *controller) scheduleIdleGeoIP(ctx context.Context) {
	attempt := func() {
		control, err := LockControl(ctx, c.root)
		if err != nil {
			return
		}
		session, err := lockSession(ctx, c.root)
		control.Close()
		if err != nil {
			return
		}
		defer session.Close()
		if err := c.updateIdleGeoIP(ctx, true); err != nil && ctx.Err() == nil {
			fmt.Fprintln(c.errOut, "SBM GeoIP scheduled update failed")
		}
	}
	attempt()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			attempt()
		}
	}
}

func (d *daemon) updateGeoIP() (Status, <-chan struct{}, error) {
	d.control.Lock()
	current := d.snapshot()
	active := d.cancel != nil && current.Profile != "" && current.State != "stopped" && current.State != "failed"
	done := d.done
	c := d.controller
	d.control.Unlock()
	if c == nil {
		return Status{}, nil, errors.New("Session update is unavailable")
	}
	if !active {
		session, err := lockSession(d.ctx, d.root)
		if err != nil {
			return Status{}, nil, err
		}
		defer session.Close()
		err = c.updateIdleGeoIP(d.ctx, false)
		return d.snapshot(), nil, err
	}
	if c.geoipUpdates == nil {
		return Status{}, nil, errors.New("Session update is unavailable")
	}
	result := make(chan error, 1)
	select {
	case c.geoipUpdates <- result:
	case <-d.ctx.Done():
		return Status{}, nil, d.ctx.Err()
	case <-done:
		return Status{}, nil, errors.New("Session stopped during update")
	}
	select {
	case err := <-result:
		return d.snapshot(), nil, err
	case <-d.ctx.Done():
		return Status{}, nil, d.ctx.Err()
	case <-done:
		return Status{}, nil, errors.New("Session stopped during update")
	}
}

func (d *daemon) resumeBackground(name string, policies ...string) error {
	session, err := lockSession(d.ctx, d.root)
	if err != nil {
		return err
	}
	if err := d.controller.recoverStopped(); err != nil {
		session.Close()
		return err
	}
	d.session = session
	d.launch(name, true, policies...)
	return nil
}
