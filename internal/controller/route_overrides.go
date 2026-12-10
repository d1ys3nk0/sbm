package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	routeOverridesFile  = "route-overrides.json"
	routeActivationLock = "route-activation.lock"
)

type overrideEdit struct {
	List      string `json:"list"`
	Operation string `json:"operation"`
	Entry     string `json:"entry"`
}

type routeOverrides struct {
	Direct []string `json:"direct"`
	Proxy  []string `json:"proxy"`
}

type overrideTarget struct {
	domain string
	prefix netip.Prefix
}

func parseOverrideTarget(value string) (overrideTarget, error) {
	ip, err := netip.ParseAddr(value)
	if err == nil && ip.Zone() == "" {
		ip = ip.Unmap()
		return overrideTarget{prefix: netip.PrefixFrom(ip, ip.BitLen())}, nil
	}
	if prefix, err := netip.ParsePrefix(value); err == nil {
		if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		return overrideTarget{prefix: prefix.Masked()}, nil
	}
	domain := strings.ToLower(strings.TrimSuffix(value, "."))
	if len(domain) <= 253 {
		valid := true
		for label := range strings.SplitSeq(domain, ".") {
			if !dnsLabel.MatchString(label) {
				valid = false
				break
			}
		}
		if valid {
			return overrideTarget{domain: domain}, nil
		}
	}
	return overrideTarget{}, errors.New("Expected an IP address, CIDR subnet, or domain")
}

func (target overrideTarget) String() string {
	if target.domain != "" {
		return target.domain
	}
	if target.prefix.IsSingleIP() {
		return target.prefix.Addr().String()
	}
	return target.prefix.String()
}

func (edit overrideEdit) validate() (overrideEdit, error) {
	if edit.List != "direct" && edit.List != "proxy" || edit.Operation != "add" && edit.Operation != "del" {
		return overrideEdit{}, ErrUsage
	}
	target, err := parseOverrideTarget(edit.Entry)
	if err != nil {
		return overrideEdit{}, err
	}
	edit.Entry = target.String()
	return edit, nil
}

func (lists *routeOverrides) readList(name string) *[]string {
	if name == "direct" {
		return &lists.Direct
	}
	return &lists.Proxy
}

func (c *controller) readRouteOverrides() (routeOverrides, error) {
	var lists *routeOverrides
	err := readJSON(c.path(routeOverridesFile), &lists)
	if errors.Is(err, os.ErrNotExist) {
		return routeOverrides{}, nil
	}
	if err != nil || lists == nil {
		return routeOverrides{}, errors.New("Could not read the SBM route overrides")
	}
	seen := map[string]bool{}
	for _, entries := range [][]string{lists.Direct, lists.Proxy} {
		for _, entry := range entries {
			target, err := parseOverrideTarget(entry)
			if err != nil || target.String() != entry || seen[entry] {
				return routeOverrides{}, errors.New("SBM route overrides contain an invalid or duplicate entry")
			}
			seen[entry] = true
		}
		slices.Sort(entries)
	}
	return *lists, nil
}

func (lists *routeOverrides) apply(edit overrideEdit) (bool, error) {
	other := "direct"
	if edit.List == "direct" {
		other = "proxy"
	}
	entries := lists.readList(edit.List)
	index, exists := slices.BinarySearch(*entries, edit.Entry)
	if edit.Operation == "del" {
		if !exists {
			return false, nil
		}
		*entries = slices.Delete(*entries, index, index+1)
		return true, nil
	}
	if slices.Contains(*lists.readList(other), edit.Entry) {
		return false, fmt.Errorf("%s is already on the %s list", edit.Entry, other)
	}
	if !exists {
		*entries = slices.Insert(*entries, index, edit.Entry)
	}
	return !exists, nil
}

func (c *controller) editIdleRouteOverrides(edit overrideEdit) (bool, error) {
	var changed bool
	err := c.locked(func() error {
		edit, err := edit.validate()
		if err != nil {
			return err
		}
		lists, err := c.readRouteOverrides()
		if err != nil {
			return err
		}
		changed, err = lists.apply(edit)
		if err != nil || !changed {
			return err
		}
		return writeJSON(c.path(routeOverridesFile), lists)
	})
	return changed, err
}

// withRouteOverrides copies the configuration layers it changes, leaving the
// session's original policy available to rebuild after additions or deletions.
func withRouteOverrides(base map[string]any, lists routeOverrides) map[string]any {
	if len(lists.Direct)+len(lists.Proxy) == 0 {
		return base
	}
	config := maps.Clone(base)
	route := maps.Clone(object(base["route"]))
	config["route"] = route
	proxyTag := ""
	for _, value := range array(config["outbounds"]) {
		outbound := object(value)
		tag, _ := outbound["tag"].(string)
		if outbound["type"] == "selector" && tag != probeSelector {
			proxyTag = tag
			break
		}
	}
	type routeOverride struct {
		overrideTarget
		outbound string
	}
	var matches []routeOverride
	for _, group := range []struct {
		entries []string
		tag     string
	}{{lists.Direct, "sbm-direct"}, {lists.Proxy, proxyTag}} {
		for _, entry := range group.entries {
			target, _ := parseOverrideTarget(entry) // Validated by the store or command.
			matches = append(matches, routeOverride{target, group.tag})
		}
	}
	slices.SortFunc(matches, func(a, b routeOverride) int {
		if order := cmp.Compare(len(b.domain), len(a.domain)); order != 0 {
			return order
		}
		if order := cmp.Compare(b.prefix.Bits(), a.prefix.Bits()); order != 0 {
			return order
		}
		return cmp.Compare(a.String(), b.String())
	})
	existing := array(route["rules"])
	index := 0
	var sniff bool
	for _, value := range existing {
		rule := object(value)
		if !beforeRouteOverrides(rule) {
			break
		}
		if rule["action"] == "sniff" && len(rule) == 1 {
			sniff = true
		}
		index++
	}
	rules := slices.Clone(existing[:index])
	if matches[0].domain != "" && !sniff {
		var tunTags []string
		for _, value := range array(config["inbounds"]) {
			inbound := object(value)
			if tag, ok := inbound["tag"].(string); ok && inbound["type"] == "tun" {
				tunTags = append(tunTags, tag)
			}
		}
		if len(tunTags) > 0 {
			rules = append(rules, map[string]any{"inbound": tunTags, "action": "sniff", "sniffer": []string{"http", "tls", "quic"}})
		}
	}
	for _, match := range matches {
		rule := map[string]any{"action": "route", "outbound": match.outbound}
		if match.domain != "" {
			rule["domain_suffix"] = []string{match.domain}
		} else {
			rule["ip_cidr"] = []string{match.prefix.String()}
		}
		rules = append(rules, rule)
	}
	route["rules"] = append(rules, existing[index:]...)
	return config
}

func beforeRouteOverrides(rule map[string]any) bool {
	switch rule["action"] {
	case "sniff", "resolve", "route-options", "hijack-dns":
		return true
	}
	inbounds, _ := rule["inbound"].([]string)
	return len(inbounds) == 1 && (inbounds[0] == "sbm-probe" || inbounds[0] == "sbm-uplink")
}

func (c *controller) routeOverrideCommand(ctx context.Context, edit overrideEdit) error {
	if err := CheckRoot(c.root); err != nil {
		return err
	}
	if edit.Operation == "list" {
		lists, err := c.readRouteOverrides()
		if err != nil {
			return err
		}
		for _, entry := range *lists.readList(edit.List) {
			if _, err := fmt.Fprintln(c.out, entry); err != nil {
				return err
			}
		}
		return nil
	}
	reply, err := c.request(ctx, Request{Action: "route-override", RouteOverride: &edit})
	if err != nil {
		if err.Error() == "unsupported command" {
			return errors.New("The running SBM service does not support route overrides. Upgrade the system SBM installation")
		}
		return err
	}
	if reply.OverrideChanged == nil {
		return errors.New("The SBM service did not confirm the route update")
	}
	if !*reply.OverrideChanged {
		_, err = fmt.Fprintln(c.out, "Route override list already up to date")
	} else if edit.Operation == "add" {
		_, err = fmt.Fprintf(c.out, "Added %s to the %s list\n", edit.Entry, edit.List)
	} else {
		_, err = fmt.Fprintf(c.out, "Removed %s from the %s list\n", edit.Entry, edit.List)
	}
	return err
}

func (c *controller) editStoppedRouteOverrides(ctx context.Context, edit overrideEdit) (bool, error) {
	session, err := lockSession(ctx, c.root)
	if err != nil {
		return false, err
	}
	defer session.Close()
	if err := c.pendingSession(); err != nil {
		return false, err
	}
	return c.editIdleRouteOverrides(edit)
}

type routeOverrideRequest struct {
	edit  overrideEdit
	reply chan routeOverrideResponse
}

type routeOverrideResponse struct {
	changed bool
	err     error
}

func (d *daemon) handleRouteOverride(edit *overrideEdit) (bool, error) {
	if edit == nil {
		return false, ErrUsage
	}
	normalized, err := edit.validate()
	if err != nil {
		return false, err
	}
	d.mu.Lock()
	worker := d.servers
	d.mu.Unlock()
	if worker == nil {
		if d.controller == nil {
			return false, errors.New("SBM route overrides are unavailable")
		}
		return d.controller.editStoppedRouteOverrides(d.ctx, normalized)
	}
	request := routeOverrideRequest{edit: normalized, reply: make(chan routeOverrideResponse, 1)}
	select {
	case worker.overrides <- request:
	case <-worker.done:
		return false, errors.New("SBM session ended before applying the route override. Retry the command")
	case <-d.ctx.Done():
		return false, d.ctx.Err()
	}
	response := <-request.reply
	return response.changed, response.err
}

var errRouteOverrideRestore = errors.New("Could not restore the previous SBM route configuration")

func (c *controller) routeInboundsReady(manageResolver bool) bool {
	// The Clash API starts before the inbounds. The managed listeners start
	// after the profile's inbounds, including its TUN.
	ports := []int{directPort}
	if manageResolver {
		ports = append(ports, macOSDNSPort)
	}
	for _, port := range ports {
		if c.run(time.Second, "", "/usr/bin/nc", "-z", "-G", "1", "127.0.0.1", strconv.Itoa(port)).code != 0 {
			return false
		}
	}
	return true
}

// The override file is the durable source of truth. Until its replacement,
// session recovery builds from the previously committed rules.
func (c *controller) editActiveRouteOverrides(ctx context.Context, profile, previous string, base map[string]any, edit overrideEdit, restart func(context.Context, string) error) (string, error) {
	lock, err := lockFile(ctx, c.path(routeActivationLock), true)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	var activated string
	err = c.locked(func() error {
		current, err := c.active()
		if err != nil || current != previous {
			return errors.New("The active SBM session changed. Retry the route override")
		}
		old, err := c.readRouteOverrides()
		if err != nil {
			return err
		}
		lists := routeOverrides{Direct: slices.Clone(old.Direct), Proxy: slices.Clone(old.Proxy)}
		changed, err := lists.apply(edit)
		if err != nil || !changed {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		candidate, err := c.stageGeneration(profile, withRouteOverrides(base, lists), false)
		if err != nil {
			return err
		}
		cleanup := candidate
		defer func() {
			if cleanup != "" {
				_ = os.Remove(c.path(cleanup))
			}
		}()
		if err := ctx.Err(); err != nil {
			return err
		}
		var replaced bool
		err = restart(ctx, candidate)
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			err = c.setActiveGeneration(candidate)
		}
		if err == nil {
			replaced, err = replaceJSON(c.path(routeOverridesFile), lists)
		}
		if err == nil {
			cleanup = previous
			activated = candidate
			return nil
		}
		var stateErr error
		if replaced {
			stateErr = writeJSON(c.path(routeOverridesFile), old)
		}
		restoreErr := restart(context.WithoutCancel(ctx), previous)
		linkErr := c.setActiveGeneration(previous)
		if rollbackErr := errors.Join(restoreErr, linkErr, stateErr); rollbackErr != nil {
			cleanup = ""
			return errors.Join(err, errRouteOverrideRestore, rollbackErr)
		}
		return fmt.Errorf("SBM could not apply the route override. The previous configuration was restored: %w", err)
	})
	return activated, err
}
