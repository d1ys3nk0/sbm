package controller

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"
)

type migrationNaming struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type migrationFile struct {
	path  string
	value any
}

func (i installation) migrate(dry bool) error {
	return i.migrateAndActivate(dry, func() error { return nil }, func() error { return nil })
}

func (i installation) migrateAndActivate(dry bool, activate, stopReplacement func() error) (retErr error) {
	if i.configDir == "" {
		return activate()
	}
	if (i.migrationFrom == "") != (i.migrationTo == "") || i.migrationFrom != "" &&
		(!namePattern.MatchString(i.migrationFrom) || !namePattern.MatchString(i.migrationTo)) {
		return ErrUsage
	}
	config := func(name string) string { return filepath.Join(i.configDir, name) }
	state := func(name string) string { return filepath.Join(i.dataDir, name) }
	marker := state("configuration-migrated.json")
	dirs := []string{i.configDir, config("profiles"), config("policies"), state("subscriptions")}
	for _, dir := range dirs {
		if err := privateDir(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	var migrated migrationNaming
	markerAlias, err := migrationAlias(marker)
	if err != nil {
		return err
	}
	if err := readJSONWithLinks(marker, &migrated, markerAlias != ""); err == nil {
		if i.migrationFrom != "" && migrated != (migrationNaming{i.migrationFrom, i.migrationTo}) {
			return errors.New("configuration migration was already applied")
		}
		for _, dir := range dirs {
			if err := privateDir(dir); err != nil {
				return err
			}
		}
		if dry {
			return nil
		}
		if err := finishMigrationPublish(markerAlias); err != nil {
			return err
		}
		if err := activate(); err != nil {
			return errors.Join(err, stopReplacement())
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("invalid configuration migration record")
	}
	saved, err := readPreferences(i.dataDir)
	if err != nil {
		return err
	}
	if saved.Autostart {
		return errors.New("stop SBM before migrating configuration")
	}
	var files []migrationFile
	var shared map[string]any
	if err := readJSON(state("policy.json"), &shared); err == nil {
		if err := normalizeLegacyPolicy(shared); err != nil {
			return err
		}
		files = append(files, migrationFile{config("policies/except-ru.json"), shared})
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, name := range []string{"sing-box-bin.json", "tailscale-cli.json", "physical-uplink.json", "route-checks.json"} {
		var value any
		if err := readJSON(state(name), &value); err == nil {
			files = append(files, migrationFile{config(name), value})
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	legacyDir := state("profiles")
	if err := privateDir(legacyDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(legacyDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	found := false
	for _, entry := range entries {
		oldName, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		if !namePattern.MatchString(oldName) {
			return errors.New("invalid legacy profile name")
		}
		name := oldName
		var old savedProfile
		if err := readJSON(filepath.Join(legacyDir, entry.Name()), &old); err != nil {
			return err
		}
		if len(old.Nodes) == 0 {
			return errors.New("empty legacy profile")
		}
		definition := profileDefinition{Type: "manual", Outbounds: old.Nodes}
		policy := old.Policy
		policyName := name
		if policy == nil {
			if !subscriptionURL(old.URL) || shared == nil {
				return errors.New("invalid legacy subscription or missing host policy")
			}
			if oldName == i.migrationFrom {
				found = true
				name = i.migrationTo
			}
			definition = profileDefinition{Type: "subscription", URL: old.URL}
			policy, policyName = shared, "except-ru"
			files = append(files, migrationFile{state("subscriptions/" + name + ".json"), old.Snapshot})
		} else {
			if err := normalizeLegacyPolicy(policy); err != nil {
				return err
			}
			files = append(files, migrationFile{config("policies/" + name + ".json"), policy})
		}
		if i.singbox != "" {
			c := &controller{root: i.dataDir, bin: i.singbox, runCommand: command, now: time.Now}
			candidate, err := clonePolicy(policy)
			if err != nil {
				return err
			}
			config, err := c.buildPolicy(candidate, old.Nodes)
			if err != nil {
				return err
			}
			lists, err := c.readRouteOverrides()
			if err != nil {
				return err
			}
			if _, err := c.stageGeneration(name, withRouteOverrides(config, lists), true); err != nil {
				return err
			}
		}
		files = append(files, migrationFile{config("profiles/" + name + ".json"), definition})
		if name != oldName {
			var pin any
			if err := readJSON(state("server-selection-"+oldName+".json"), &pin); err == nil {
				files = append(files, migrationFile{state("server-selection-" + name + ".json"), pin})
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if saved.Profile == oldName {
			saved.Profile = name
			if saved.Policy == "" {
				saved.Policy = policyName
			}
		}
	}
	if i.migrationFrom != "" && !found {
		return errors.New("migration source must name an existing legacy subscription")
	}

	destinations := make(map[string]bool)
	var pending []migrationFile
	var aliases []string
	for _, file := range files {
		if destinations[file.path] {
			return errors.New("migration destination names collide")
		}
		destinations[file.path] = true
		alias, err := migrationAlias(file.path)
		if err != nil {
			return err
		}
		present, err := matchesMigrationFile(file, alias != "")
		if err != nil {
			return err
		}
		if !present {
			pending = append(pending, file)
		} else if alias != "" {
			aliases = append(aliases, alias)
		}
	}
	if dry {
		return nil
	}
	for _, alias := range aliases {
		if err := finishMigrationPublish(alias); err != nil {
			return err
		}
	}
	var rollback []func() error
	defer func() {
		if retErr == nil {
			return
		}
		for n := len(rollback) - 1; n >= 0; n-- {
			retErr = errors.Join(retErr, rollback[n]())
		}
	}()
	for _, dir := range dirs {
		if err := os.Mkdir(dir, 0700); err == nil {
			rollback = append(rollback, func() error { return os.Remove(dir) })
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := privateDir(dir); err != nil {
			return err
		}
	}
	for _, file := range pending {
		created, err := createJSON(file.path, file.value)
		if created {
			rollback = append(rollback, func() error { return os.Remove(file.path) })
		}
		if err != nil {
			return err
		}
	}
	old, err := readPreferences(i.dataDir)
	if err != nil {
		return err
	}
	if old != saved {
		path := state("desired.json")
		previous, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		changed, err := replaceJSON(path, saved)
		if changed {
			rollback = append(rollback, func() error { return atomicInstall(path, previous, 0600) })
		}
		if err != nil {
			return err
		}
	}
	if err := activate(); err != nil {
		return errors.Join(err, stopReplacement())
	}
	created, err := createJSON(marker, migrationNaming{i.migrationFrom, i.migrationTo})
	if created {
		rollback = append(rollback, func() error { return os.Remove(marker) })
	}
	if err != nil {
		return errors.Join(err, stopReplacement())
	}
	return nil
}

func normalizeLegacyPolicy(policy map[string]any) error {
	var selectors int
	for _, value := range array(policy["outbounds"]) {
		outbound := object(value)
		switch outbound["type"] {
		case "selector", "urltest":
			selectors++
			tag, ok := outbound["tag"].(string)
			if !ok || tag == "" {
				return errors.New("legacy policy selector has no tag")
			}
			clear(outbound)
			outbound["tag"], outbound["type"] = tag, "selector"
		case "direct", "block", "dns":
		default:
			return errors.New("legacy policy contains unsupported outbounds")
		}
	}
	if selectors != 1 {
		return errors.New("legacy policy requires exactly one selector")
	}
	return nil
}

func matchesMigrationFile(file migrationFile, staged bool) (bool, error) {
	var have, want any
	err := readJSONWithLinks(file.path, &have, staged)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	data, err := json.Marshal(file.value)
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(data, &want); err != nil {
		return false, err
	}
	if !reflect.DeepEqual(have, want) {
		return false, errors.New("configuration destination already exists with different contents")
	}
	return true, nil
}

// A crash after link and before unlink can leave both names. Only accept
// the second link if it is the staging file inside a private staging directory.
func migrationAlias(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 2 || !info.Mode().IsRegular() {
		return "", nil
	}
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".sbm-") {
			continue
		}
		staging := filepath.Join(dir, entry.Name())
		if privateDir(staging) != nil {
			continue
		}
		alias := filepath.Join(staging, "value")
		if other, err := os.Lstat(alias); err == nil && os.SameFile(info, other) {
			return alias, nil
		}
	}
	return "", nil
}

func finishMigrationPublish(alias string) error {
	if alias == "" {
		return nil
	}
	if err := os.Remove(alias); err != nil {
		return err
	}
	dir := filepath.Dir(alias)
	if err := syncDir(dir); err != nil {
		return err
	}
	if err := os.Remove(dir); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dir))
}

func createJSON(path string, value any) (bool, error) {
	dir, err := os.MkdirTemp(filepath.Dir(path), ".sbm-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(dir)
	temp := filepath.Join(dir, "value")
	if err := writeJSON(temp, value); err != nil {
		return false, err
	}
	if err := os.Link(temp, path); err != nil {
		return false, err
	}
	return true, finishMigrationPublish(temp)
}
