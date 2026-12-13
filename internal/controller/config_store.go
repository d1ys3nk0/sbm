package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func (c *controller) configPath(name string) string {
	if c.configRoot == "" {
		return c.path(name)
	}
	return filepath.Join(c.configRoot, name)
}

func privateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || !info.IsDir() || info.Mode().Perm() != 0700 {
		return fmt.Errorf("unsafe SBM directory %s", filepath.Base(path))
	}
	return nil
}

func (c *controller) definitionDir(kind string) (string, error) {
	if c.configRoot != "" {
		if err := privateDir(c.configRoot); err != nil {
			return "", err
		}
	}
	dir := c.configPath(kind)
	if c.configRoot != "" {
		if err := privateDir(dir); err != nil {
			return "", err
		}
	}
	return dir, nil
}

func (c *controller) definitionPath(kind, name string) (string, error) {
	if !namePattern.MatchString(name) {
		return "", ErrUsage
	}
	dir, err := c.definitionDir(kind)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name+".json"), nil
}

func (c *controller) listDefinitions(kind string) error {
	dir, err := c.definitionDir(kind)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !namePattern.MatchString(name) {
			continue
		}
		var value map[string]any
		if err := readJSON(filepath.Join(dir, entry.Name()), &value); err != nil {
			return err
		}
		fmt.Fprintln(c.out, name)
	}
	return nil
}
