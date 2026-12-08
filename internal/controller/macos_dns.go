package controller

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const (
	macOSDNSTag  = "sbm-system-dns"
	macOSDNSPort = 1053
	scutil       = "/usr/sbin/scutil"
)

var (
	primaryService = regexp.MustCompile(`(?m)^\s*PrimaryService\s*:\s*([0-9A-Fa-f-]{36})\s*$`)
	resolverBlock  = regexp.MustCompile(`(?m)^resolver #[0-9]+\s*$`)
	resolverDomain = regexp.MustCompile(`(?m)^\s*domain\s*:`)
	resolverServer = regexp.MustCompile(`(?m)^\s*nameserver\[[0-9]+\]\s*:\s*(\S+)`)
)

type resolverOverride struct {
	done  <-chan struct{}
	check func() bool
	close func()
}

func macOSDNSConfigured(path string) (bool, error) {
	var config struct {
		Inbounds []struct {
			Tag        string
			Type       string
			Listen     string
			ListenPort int `json:"listen_port"`
		}
	}
	if err := readJSON(path, &config); err != nil {
		return false, errors.New("Could not inspect the generated DNS configuration")
	}
	for _, inbound := range config.Inbounds {
		if inbound.Tag == macOSDNSTag {
			if inbound.Type != "direct" || inbound.Listen != "127.0.0.1" || inbound.ListenPort != macOSDNSPort {
				return false, errors.New("Invalid SBM macOS DNS listener")
			}
			return true, nil
		}
	}
	return false, nil
}

func hasOnlySBMDefaultDNS(output string) bool {
	general, _, _ := strings.Cut(output, "DNS configuration (for scoped queries)")
	count := 0
	for _, block := range resolverBlock.Split(general, -1)[1:] {
		if resolverDomain.MatchString(block) || strings.Contains(block, "Supplemental") {
			continue
		}
		for _, match := range resolverServer.FindAllStringSubmatch(block, -1) {
			if match[1] != "127.0.0.1" {
				return false
			}
			count++
		}
	}
	return count == 1
}

func (c *controller) openMacOSResolver(ctx context.Context) (*resolverOverride, error) {
	readService := func() string {
		state := c.run(2*time.Second, "show State:/Network/Global/IPv4\n", scutil)
		match := primaryService.FindStringSubmatch(state.stdout)
		if state.code != 0 || len(match) != 2 {
			return ""
		}
		return match[1]
	}
	service := readService()
	if service == "" {
		return nil, errors.New("Could not identify the primary macOS network service")
	}
	key := "Setup:/Network/Service/" + service + "/DNS"
	state := c.run(2*time.Second, "show "+key+"\n", scutil)
	if state.code != 0 || !strings.Contains(state.stdout, "No such key") {
		return nil, errors.New("The primary macOS service already has a DNS override")
	}
	cmd := exec.Command(scutil)
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		input.Close()
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		cmd.Wait()
		close(done)
	}()
	release := func() {
		input.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	}
	if _, err := fmt.Fprintf(input, "d.init\nd.add ServerAddresses * 127.0.0.1\nd.add ServerPort # %d\nadd %s temporary\n", macOSDNSPort, key); err != nil {
		release()
		return nil, err
	}
	check := func() bool {
		state := c.run(2*time.Second, "", scutil, "--dns")
		return state.code == 0 && hasOnlySBMDefaultDNS(state.stdout) && readService() == service
	}
	deadline := time.Now().Add(5 * time.Second)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		select {
		case <-done:
			release()
			return nil, errors.New("Could not register the temporary macOS DNS override")
		default:
		}
		if check() {
			return &resolverOverride{done: done, check: check, close: release}, nil
		}
		if !pause(ctx, 200*time.Millisecond) {
			break
		}
	}
	release()
	return nil, errors.New("macOS did not select the SBM DNS resolver")
}
