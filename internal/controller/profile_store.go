package controller

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/d1ys3nk0/sbm/internal/inputs"
)

type profileDefinition struct {
	Type      string           `json:"type"`
	URL       string           `json:"url,omitempty"`
	Outbounds []map[string]any `json:"outbounds,omitempty"`
}

func subscriptionURL(source string) bool {
	u, err := url.Parse(source)
	return err == nil && u.Scheme == "https" && u.Hostname() != ""
}

func (c *controller) readProfile(path string, profile *savedProfile) error {
	if c.configRoot == "" {
		return readJSON(path, profile)
	}
	var definition profileDefinition
	if err := readJSON(path, &definition); err != nil {
		return err
	}
	switch definition.Type {
	case "manual":
		if definition.URL == "" && len(definition.Outbounds) != 0 {
			for _, node := range definition.Outbounds {
				server, _ := node["server"].(string)
				typ, _ := node["type"].(string)
				if server == "" || typ == "" || typ == "selector" || typ == "urltest" || typ == "direct" || typ == "block" || typ == "dns" {
					return errors.New("invalid manual outbound")
				}
			}
			profile.Nodes = definition.Outbounds
			return nil
		}
	case "subscription":
		if subscriptionURL(definition.URL) && len(definition.Outbounds) == 0 {
			name := strings.TrimSuffix(filepath.Base(path), ".json")
			cachePath, err := c.cachePath(name)
			if err != nil {
				return err
			}
			var snapshot inputs.Snapshot
			if err := readJSON(cachePath, &snapshot); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			profile.URL = definition.URL
			if snapshot.URL == definition.URL && len(snapshot.Nodes) != 0 {
				profile.Snapshot = snapshot
			}
			return nil
		}
	}
	return errors.New("invalid profile definition or subscription cache")
}

func (c *controller) cachePath(name string) (string, error) {
	dir := c.path("subscriptions")
	if err := privateDir(dir); err != nil {
		return "", err
	}
	return filepath.Join(dir, name+".json"), nil
}

func (c *controller) saveSnapshot(name string, profile savedProfile) error {
	if c.configRoot == "" {
		path, err := c.sourcePath(name)
		if err != nil {
			return err
		}
		return writeJSON(path, profile)
	}
	path, err := c.cachePath(name)
	if err != nil {
		return err
	}
	return writeJSON(path, profile.Snapshot)
}

func (c *controller) subscribeDefinition(name, source string) error {
	if !subscriptionURL(source) {
		return errors.New("subscription requires an HTTPS URL")
	}
	path, err := c.sourcePath(name)
	if err != nil {
		return err
	}
	cache, err := c.cachePath(name)
	if err != nil {
		return err
	}
	return c.locked(func() error {
		var existing profileDefinition
		if err := readJSON(path, &existing); err == nil {
			if existing.Type == "subscription" && existing.URL == source && len(existing.Outbounds) == 0 {
				var cached savedProfile
				if err := c.readProfile(path, &cached); err != nil {
					return err
				} else if len(cached.Nodes) != 0 {
					return nil
				}
			} else {
				return errors.New("A different profile already exists under that name")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		snapshot, err := c.fetchSnapshot(context.Background(), source)
		if err != nil {
			return err
		}
		if err := writeJSON(cache, snapshot); err != nil {
			return err
		}
		return writeJSON(path, profileDefinition{Type: "subscription", URL: source})
	})
}

func (c *controller) fetchSnapshot(ctx context.Context, source string) (inputs.Snapshot, error) {
	var snapshot inputs.Snapshot
	var err error
	if c.fetchContext != nil {
		snapshot, err = c.fetchContext(ctx, source, c.bin)
	} else {
		snapshot, err = c.fetch(source, c.bin)
	}
	if err != nil {
		return inputs.Snapshot{}, err
	}
	if len(snapshot.Nodes) == 0 {
		return inputs.Snapshot{}, errors.New("empty subscription")
	}
	snapshot.URL = source
	return snapshot, nil
}
