package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/d1ys3nk0/sbm/internal/inputs"
)

func (c *controller) updateGeoIP(ctx context.Context, scheduled bool, policy map[string]any, activate func() error) error {
	if c.geoipUpdate != nil {
		return c.geoipUpdate(ctx, scheduled, policy, activate)
	}
	return inputs.UpdateGeoIPForPolicyContext(ctx, c.root, c.bin, scheduled, policy, activate)
}

func (c *controller) updateIdleGeoIP(ctx context.Context, scheduled bool) error {
	if err := c.pendingSession(); err != nil {
		return err
	}
	if c.configRoot != "" {
		return c.updateConfiguredGeoIP(ctx, scheduled)
	}
	policy, err := inputs.GeoIPPolicy(c.root)
	if err != nil {
		return err
	}
	return c.updateGeoIP(ctx, scheduled, policy, nil)
}

func (c *controller) updateConfiguredGeoIP(ctx context.Context, scheduled bool) error {
	dir, err := c.definitionDir("policies")
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var combined map[string]any = map[string]any{}
	var failures error
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !namePattern.MatchString(name) {
			continue
		}
		var policy map[string]any
		if err := readJSON(filepath.Join(dir, entry.Name()), &policy); err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		for _, ruleSet := range array(object(policy["route"])["rule_set"]) {
			if object(ruleSet)["tag"] == "geoip-ru" {
				combined = policy
				break
			}
		}
	}
	return errors.Join(failures, c.updateGeoIP(ctx, scheduled, combined, nil))
}
