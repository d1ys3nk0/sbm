package controller

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/d1ys3nk0/sbm/internal/inputs"
)

const (
	defaultRoot     = "/var/lib/sbm"
	job             = "system/io.github.d1ys3nk0.sbm"
	checkURL        = "https://www.gstatic.com/generate_204"
	bodyCheckURL    = "https://speed.cloudflare.com/__down?bytes=32768"
	bodyFallbackURL = "https://lil1-rbx.speedtest.network.ovh.net/files/1Mb.dat"
	uplinkURL       = "https://www.apple.com/library/test/success.html"
	probePort       = 17987
	directPort      = 17988
	apiPort         = 17986
)

var (
	namePattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	generationPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*\.[0-9]+\.json$`)
	interfacePattern  = regexp.MustCompile(`(?m)^\s*interface:\s*(en[0-9]+)\s*$`)
	runningPattern    = regexp.MustCompile(`(?m)^\s*state = running$`)
)

type result struct {
	stdout string
	code   int
}

type controller struct {
	openResolver func(context.Context) (*resolverOverride, error)
	root         string
	configRoot   string
	policyName   string
	bin          string
	out          io.Writer
	errOut       io.Writer
	runCommand   func(context.Context, string, string, ...string) result
	fetch        func(string, string) (inputs.Snapshot, error)
	fetchContext func(context.Context, string, string) (inputs.Snapshot, error)
	now          func() time.Time
	geoipUpdates chan chan error
	geoipUpdate  func(context.Context, bool, map[string]any, func() error) error
}

func defaultBinary() string {
	if runtime.GOARCH == "amd64" {
		return "/usr/local/bin/sing-box"
	}
	return "/opt/homebrew/bin/sing-box"
}

func (c *controller) run(timeout time.Duration, stdin, executable string, args ...string) result {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return c.runCommand(ctx, stdin, executable, args...)
}

func command(ctx context.Context, stdin, executable string, args ...string) result {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return result{stdout.String(), exit.ExitCode()}
		}
		return result{stdout.String(), -1}
	}
	return result{stdout.String(), 0}
}

var ErrUsage = errors.New("invalid command or arguments")

func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return MainContext(context.Background(), args, stdin, stdout, stderr)
}

func MainContext(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return mainContext(ctx, args, stdin, stdout, func() (*controller, error) {
		if os.Geteuid() != 0 {
			return nil, errors.New("Run SBM with sudo")
		}
		syscall.Umask(0077)
		return &controller{root: defaultRoot, configRoot: "/etc/sbm", bin: defaultBinary(), out: stdout, errOut: stderr, runCommand: command, fetch: inputs.FetchSubscription, geoipUpdates: make(chan chan error), fetchContext: inputs.FetchSubscriptionContext, now: time.Now}, nil
	})
}

func mainContext(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, setup func() (*controller, error)) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(stdout, "Usage: sbm <command> [arguments]")
		fmt.Fprintln(stdout, "Commands: install, uninstall, subscribe, import, profiles, policies, check, start, run, stop, toggle, status, servers, select, probe, direct, proxy, update-geoip")
		fmt.Fprintln(stdout, "Session selection: sbm start|run|toggle|check [-o NAME] [-p NAME]")
		fmt.Fprintln(stdout, "Install: sbm install [--dry-run] [--rename-subscription OLD NEW]")
		fmt.Fprintln(stdout, "Status: sbm status [-v | --verbose] [--json]")
		fmt.Fprintln(stdout, "Route probe: sbm probe <domain-or-ip> [--port <port>]")
		fmt.Fprintln(stdout, "Route overrides: sbm direct|proxy list | add <entry> | del <entry>")
		return nil
	}
	if len(args) == 0 {
		return ErrUsage
	}
	want := map[string]int{"subscribe": 3, "import": 3, "profiles": 1, "policies": 1, "check": 2, "start": 2, "run": 2, "toggle": 2, "stop": 1, "status": 1, "servers": 1, "select": 2, "daemon": 1, "update-geoip": 1, "install": 1, "uninstall": 1, "probe": 2}
	n, ok := want[args[0]]
	var selection pair
	switch args[0] {
	case "start", "run", "toggle", "check":
		var err error
		selection, err = parsePair(args[1:])
		if err != nil {
			return err
		}
		n = len(args)
	}
	var target probeTarget
	if args[0] == "probe" {
		var err error
		target, err = parseProbeTarget(args[1:])
		if err != nil {
			return err
		}
		n = len(args)
	}
	var edit overrideEdit
	if args[0] == "direct" || args[0] == "proxy" {
		if len(args) == 2 && args[1] == "list" {
			edit = overrideEdit{List: args[0], Operation: "list"}
		} else if len(args) == 3 {
			var err error
			edit, err = (overrideEdit{args[0], args[1], args[2]}).validate()
			if err != nil {
				return err
			}
		} else {
			return ErrUsage
		}
		n, ok = len(args), true
	}
	var verbose, jsonStatus bool
	if args[0] == "status" {
		for _, arg := range args[1:] {
			switch {
			case (arg == "-v" || arg == "--verbose") && !verbose:
				verbose = true
			case arg == "--json" && !jsonStatus:
				jsonStatus = true
			default:
				return ErrUsage
			}
		}
		n = len(args)
	}
	var dryRun bool
	var migrateFrom, migrateTo string
	if args[0] == "install" {
		n = len(args)
		for index := 1; index < len(args); index++ {
			switch args[index] {
			case "--dry-run":
				if dryRun {
					return ErrUsage
				}
				dryRun = true
			case "--rename-subscription":
				if migrateFrom != "" || index+2 >= len(args) {
					return ErrUsage
				}
				migrateFrom, migrateTo = args[index+1], args[index+2]
				if !namePattern.MatchString(migrateFrom) || !namePattern.MatchString(migrateTo) {
					return ErrUsage
				}
				index += 2
			default:
				return ErrUsage
			}
		}
	}
	if !ok || len(args) != n {
		return ErrUsage
	}
	if (args[0] == "subscribe" || args[0] == "import") && !namePattern.MatchString(args[1]) {
		return ErrUsage
	}
	if args[0] == "select" && args[1] != autoServer && !serverIDPattern.MatchString(args[1]) {
		return ErrUsage
	}
	if args[0] == "import" && args[2] != "-" {
		return ErrUsage
	}
	c, err := setup()
	if err != nil {
		return err
	}
	if args[0] != "stop" && args[0] != "status" && args[0] != "install" {
		if err := c.configureBinary(); err != nil {
			return err
		}
	}
	switch args[0] {
	case "subscribe":
		url := args[2]
		if url == "-" {
			line, err := bufio.NewReader(stdin).ReadString('\n')
			if err != nil && err != io.EOF {
				return errors.New("Could not read subscription URL")
			}
			url = strings.TrimSpace(line)
		}
		return c.subscribe(args[1], url)
	case "import":
		return c.importProfile(args[1], stdin)
	case "profiles":
		return c.profiles()
	case "policies":
		return c.listDefinitions("policies")
	case "check":
		selection, err := c.resolvePair(selection)
		if err != nil {
			return err
		}
		c.policyName = selection.Policy
		return c.validatePair(ctx, selection.Profile, false)
	case "direct", "proxy":
		return c.routeOverrideCommand(ctx, edit)
	case "probe":
		if err := CheckRoot(c.root); err != nil {
			return err
		}
		probeCtx, cancel := context.WithTimeout(ctx, routeProbeTimeout)
		defer cancel()
		lock, err := lockFile(probeCtx, c.path(routeActivationLock), true)
		if err != nil {
			return err
		}
		defer lock.Close()
		return c.probeRoute(probeCtx, target, fmt.Sprintf("http://127.0.0.1:%d", apiPort))
	case "daemon":
		return serveDaemon(ctx, c)
	case "run":
		control, err := LockControl(ctx, c.root)
		if err != nil {
			return err
		}
		ready, done := make(chan error, 1), make(chan error, 1)
		go func() { done <- foreground(ctx, c, selection.Profile, ready, selection.Policy) }()
		err = <-ready
		control.Close()
		if err != nil {
			return err
		}
		return <-done
	case "servers", "select":
		req := Request{Action: args[0]}
		if req.Action == "select" {
			req.ServerID = args[1]
		}
		reply, err := c.request(ctx, req)
		if err != nil {
			return err
		}
		if req.Action == "servers" {
			printServers(stdout, reply)
		} else {
			printServerStatus(stdout, reply.ServerStatus)
		}
		return nil
	case "start", "stop", "toggle", "status":
		request := Request{Action: args[0]}
		request.Profile, request.Policy = selection.Profile, selection.Policy
		status, err := c.request(ctx, request)
		if err != nil {
			return err
		}
		if jsonStatus {
			return json.NewEncoder(stdout).Encode(status)
		}
		fmt.Fprintf(stdout, "State: %s\nMode: %s\nProfile: %s\nPolicy: %s\nDesired profile: %s\nDesired policy: %s\nLast profile: %s\nLast policy: %s\nHealth: %s\n", status.State, status.Mode, status.Profile, status.Policy, status.DesiredProfile, status.DesiredPolicy, status.LastProfile, status.LastPolicy, status.Health)
		if args[0] == "status" {
			printDiagnostics(stdout, status, verbose, c.now())
		}
		if status.Error != "" {
			fmt.Fprintf(stdout, "Error: %s\n", status.Error)
		}
		return nil
	case "update-geoip":
		_, err := c.request(ctx, Request{Action: "update-geoip"})
		return err
	case "install":
		result, err := installResultWithMigration(ctx, dryRun, migrateFrom, migrateTo)
		if err == nil {
			fmt.Fprintln(stdout, result)
		}
		return err
	case "uninstall":
		if _, err := os.Lstat(c.root); err == nil {
			if _, err := c.request(ctx, Request{Action: "stop"}); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return Uninstall(ctx)
	}
	return ErrUsage
}

func (c *controller) path(name string) string { return filepath.Join(c.root, name) }

func (c *controller) configureBinary() error {
	if c.configRoot != "" {
		if err := privateDir(c.configRoot); err != nil {
			return err
		}
	}
	path := c.configPath("sing-box-bin.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("Could not inspect sing-box path configuration")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || stat.Uid != 0 || info.Mode().Perm()&0022 != 0 {
		return errors.New("sing-box path configuration must be a root-owned, non-writable regular file")
	}
	var bin string
	if err := readJSON(path, &bin); err != nil || !filepath.IsAbs(bin) {
		return errors.New("sing-box path configuration must contain an absolute path")
	}
	c.bin = bin
	return nil
}

func readJSON(path string, value any) error {
	return readJSONWithLinks(path, value, false)
}

func readJSONWithLinks(path string, value any, staged bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || (!staged && stat.Nlink != 1 || staged && stat.Nlink != 2) || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return fmt.Errorf("Unsafe state file %s", filepath.Base(path))
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, (16<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 16<<20 {
		return fmt.Errorf("State file too large: %s", filepath.Base(path))
	}
	if err := json.Unmarshal(data, value); err != nil {
		return fmt.Errorf("Invalid state file %s", filepath.Base(path))
	}
	return nil
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func writeJSON(path string, value any) error {
	_, err := replaceJSON(path, value)
	return err
}

// replaceJSON reports whether the rename happened, even if syncing the
// directory fails afterward.
func replaceJSON(path string, value any) (replaced bool, err error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return false, err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".sbm-")
	if err != nil {
		return false, err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(append(data, '\n')); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, err
	}
	if err = os.Rename(file.Name(), path); err != nil {
		return false, err
	}
	return true, syncDir(filepath.Dir(path))
}

func (c *controller) locked(fn func() error) error {
	if c.configRoot != "" {
		if err := privateDir(c.root); err != nil {
			return err
		}
	}
	f, err := lockFile(context.Background(), c.path("operation.lock"), true)
	if err != nil {
		return errors.New("Could not acquire SBM operation lock")
	}
	defer f.Close()

	return fn()
}

func (c *controller) sourcePath(name string) (string, error) {
	if !namePattern.MatchString(name) {
		return "", errors.New("Use a lowercase subscription name, up to 64 characters")
	}
	return c.definitionPath("profiles", name)
}

func (c *controller) active() (string, error) {
	generation, err := os.Readlink(c.path("active.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || !generationPattern.MatchString(generation) {
		return "", errors.New("Invalid active SBM generation")
	}
	return generation, nil
}

func (c *controller) subscribe(name, url string) error {
	if c.configRoot != "" {
		return c.subscribeDefinition(name, url)
	}
	path, err := c.sourcePath(name)
	if err != nil {
		return err
	}
	checkExisting := func() (bool, error) {
		var profile savedProfile
		err := readJSON(path, &profile)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, errors.New("Could not read existing profile")
		}
		if profile.Policy == nil && profile.URL == url && len(profile.Nodes) != 0 {
			return true, nil
		}
		return false, errors.New("A different profile already exists under that name")
	}
	var exists bool
	if err := c.locked(func() error { var e error; exists, e = checkExisting(); return e }); err != nil {
		return err
	}
	if exists {
		return nil
	}
	var snapshot inputs.Snapshot
	if c.fetchContext != nil {
		snapshot, err = c.fetchContext(context.Background(), url, c.bin)
	} else {
		snapshot, err = c.fetch(url, c.bin)
	}
	if err != nil {
		return err
	}
	return c.locked(func() error {
		exists, err := checkExisting()
		if err != nil || exists {
			return err
		}
		return writeJSON(path, snapshot)
	})
}

func (c *controller) profiles() error {
	if c.configRoot != "" {
		return c.listDefinitions("profiles")
	}
	paths, err := filepath.Glob(c.path("profiles/*.json"))
	if err != nil {
		return err
	}
	sort.Strings(paths)
	for _, path := range paths {
		fmt.Fprintln(c.out, strings.TrimSuffix(filepath.Base(path), ".json"))
	}
	return nil
}

func (c *controller) check(name string) error {
	return c.validatePair(context.Background(), name, false)
}

func (c *controller) validatePair(ctx context.Context, name string, cacheBootstrap bool) error {
	if c.configRoot != "" {
		if err := privateDir(c.root); err != nil {
			return err
		}
	}
	path, err := c.sourcePath(name)
	if err != nil {
		return err
	}
	validate := func() error {
		var profile savedProfile
		if err := c.readProfile(path, &profile); err != nil {
			return errors.New("Unknown or invalid profile")
		}
		bootstrap := profile.URL != "" && len(profile.Nodes) == 0
		if bootstrap {
			snapshot, err := c.fetchSnapshot(ctx, profile.URL)
			if err != nil {
				return err
			}
			profile.Snapshot = snapshot
		}
		config, err := c.buildProfile(profile)
		if err != nil {
			return err
		}
		lists, err := c.readRouteOverrides()
		if err != nil {
			return err
		}
		if _, err := c.publish(name, withRouteOverrides(config, lists), true); err != nil {
			return err
		}
		if bootstrap && cacheBootstrap {
			if err := c.locked(func() error {
				var current savedProfile
				if err := c.readProfile(path, &current); err != nil || current.URL != profile.URL {
					return errors.New("Subscription changed during validation. Retry connect")
				}
				if len(current.Nodes) != 0 {
					return nil
				}
				return c.saveSnapshot(name, profile)
			}); err != nil {
				return err
			}
		}
		fmt.Fprintf(c.out, "Validated %d nodes with the selected policy\n", len(profile.Nodes))
		return nil
	}
	if c.configRoot != "" {
		return validate()
	}
	return c.locked(validate)
}

func (c *controller) connect(name string) error {
	return c.prepare(name, true)
}

func (c *controller) prepare(name string, launch bool) error {
	return c.prepareContext(context.Background(), name, launch)
}

func (c *controller) prepareContext(ctx context.Context, name string, launch bool) error {
	return c.prepareSessionContext(ctx, name, launch, nil)
}

func (c *controller) prepareSessionContext(ctx context.Context, name string, launch bool, sessionBase *map[string]any) error {
	path, err := c.sourcePath(name)
	if err != nil {
		return err
	}
	var old savedProfile
	if err := c.readProfile(path, &old); err != nil {
		return errors.New("Unknown or invalid profile")
	}
	snapshot := old
	refreshed := false
	if old.URL != "" {
		updated, fetchErr := c.fetchSnapshot(ctx, old.URL)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		refreshed = fetchErr == nil
		if refreshed {
			snapshot.Snapshot = updated
		} else if len(old.Nodes) == 0 {
			return fetchErr
		} else {
			fmt.Fprintln(c.errOut, "Using the last saved subscription")
		}
	}
	return c.locked(func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var current savedProfile
		if c.readProfile(path, &current) != nil || !reflect.DeepEqual(current, old) {
			return errors.New("Subscription changed during refresh. Retry connect")
		}
		previous, err := c.active()
		if err != nil {
			return err
		}
		lists, err := c.readRouteOverrides()
		if err != nil {
			return err
		}
		buildAndStage := func(profile savedProfile) (string, map[string]any, error) {
			config, err := c.buildProfile(profile)
			if err != nil {
				return "", nil, err
			}
			generation, err := c.stageGeneration(name, withRouteOverrides(config, lists), false)
			return generation, config, err
		}
		generation, config, err := buildAndStage(snapshot)
		if err != nil && refreshed && len(old.Nodes) != 0 {
			snapshot = old
			refreshed = false
			generation, config, err = buildAndStage(old)
			fmt.Fprintln(c.errOut, "Updated nodes failed validation. Using the last saved subscription")
		}
		if err != nil {
			return err
		}
		if refreshed && snapshot.URL != "" {
			if err := c.saveSnapshot(name, snapshot); err != nil {
				_ = os.Remove(c.path(generation))
				return err
			}
		}
		if err := c.setActiveGeneration(generation); err != nil {
			return err
		}
		if sessionBase != nil {
			*sessionBase = config
		}

		if launch {
			if err := c.reconcile(generation, previous != generation); err != nil {
				return err
			}
		}
		paths, _ := filepath.Glob(c.path("*.json"))
		for _, path := range paths {
			base := filepath.Base(path)
			if generationPattern.MatchString(base) && base != generation {
				_ = os.Remove(path)
			}
		}
		return nil
	})
}

func (c *controller) stop() error {
	return c.locked(func() error {
		if err := os.Remove(c.path("active.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := syncDir(c.root); err != nil {
			return err
		}
		return c.reconcile("", false)
	})
}

func (c *controller) publish(name string, config map[string]any, checkOnly bool) (string, error) {
	generation, err := c.stageGeneration(name, config, checkOnly)
	if err != nil || checkOnly {
		return generation, err
	}
	return generation, c.setActiveGeneration(generation)
}

func (c *controller) stageGeneration(name string, config map[string]any, checkOnly bool) (string, error) {
	parent := c.root
	if checkOnly {
		parent = ""
	}
	dir, err := os.MkdirTemp(parent, "candidate-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	candidate := filepath.Join(dir, "config.json")
	if err := writeJSON(candidate, config); err != nil {
		return "", err
	}
	if c.run(15*time.Second, "", c.bin, "check", "-c", candidate).code != 0 {
		return "", errors.New("sing-box rejected the generated configuration")
	}
	if checkOnly {
		return "", nil
	}
	for timestamp := c.now().UnixNano(); ; timestamp++ {
		generation := name + "." + strconv.FormatInt(timestamp, 10) + ".json"
		err := os.Link(candidate, c.path(generation))
		if !errors.Is(err, os.ErrExist) {
			return generation, err
		}
	}
}

func (c *controller) setActiveGeneration(generation string) error {
	dir, err := os.MkdirTemp(c.root, "active-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	link := filepath.Join(dir, "active")
	if err := os.Symlink(generation, link); err != nil {
		return err
	}
	if err := os.Rename(link, c.path("active.json")); err != nil {
		return err
	}
	return syncDir(c.root)
}
