package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/d1ys3nk0/sbm/internal/inputs"
)

type savedProfile struct {
	inputs.Snapshot
	Policy map[string]any `json:"policy,omitempty"`
}

func (c *controller) buildProfile(profile savedProfile) (map[string]any, error) {
	if profile.Policy == nil {
		return c.build(profile.Nodes)
	}
	policy, err := clonePolicy(profile.Policy)
	if err != nil {
		return nil, err
	}
	return c.buildPolicy(policy, profile.Nodes)
}

func clonePolicy(policy map[string]any) (map[string]any, error) {
	data, err := json.Marshal(policy)
	if err != nil {
		return nil, err
	}
	var copy map[string]any
	err = json.Unmarshal(data, &copy)
	return copy, err
}

func (c *controller) importProfile(name string, source io.Reader) error {
	path, err := c.sourcePath(name)
	if err != nil {
		return err
	}
	local, err := inputs.ConvertLocalProfile(source)
	if err != nil {
		return err
	}
	if c.configRoot != "" {
		return c.importDefinition(name, path, local)
	}
	return c.locked(func() error {
		profile := savedProfile{Snapshot: inputs.Snapshot{Nodes: local.Nodes}, Policy: local.Policy}
		var existing savedProfile
		err := readJSON(path, &existing)
		if err == nil {
			want, wantErr := json.Marshal(profile)
			have, haveErr := json.Marshal(existing)
			if wantErr == nil && haveErr == nil && bytes.Equal(want, have) {
				return nil
			}
			return errors.New("A different profile already exists under that name")
		}
		if !errors.Is(err, os.ErrNotExist) {
			return errors.New("Could not read existing profile")
		}
		config, err := c.buildProfile(profile)
		if err != nil {
			return err
		}
		if _, err = c.publish(name, config, true); err != nil {
			return err
		}
		return writeJSON(path, profile)
	})
}

func (c *controller) importDefinition(name, profilePath string, local inputs.LocalProfile) error {
	policyPath, err := c.definitionPath("policies", name)
	if err != nil {
		return err
	}
	files := []migrationFile{
		{profilePath, profileDefinition{Type: "manual", Outbounds: local.Nodes}},
		{policyPath, local.Policy},
	}
	return c.locked(func() (retErr error) {
		var missing []migrationFile
		for _, file := range files {
			present, err := matchesMigrationFile(file, false)
			if err != nil {
				return err
			}
			if !present {
				missing = append(missing, file)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		config, err := c.buildProfile(savedProfile{Snapshot: inputs.Snapshot{Nodes: local.Nodes}, Policy: local.Policy})
		if err != nil {
			return err
		}
		if _, err := c.stageGeneration(name, config, true); err != nil {
			return err
		}
		var created []string
		defer func() {
			if retErr == nil {
				return
			}
			for _, path := range created {
				retErr = errors.Join(retErr, os.Remove(path))
			}
		}()
		for _, file := range missing {
			ok, err := createJSON(file.path, file.value)
			if ok {
				created = append(created, file.path)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}
