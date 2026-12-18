package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	resolverPort   = regexp.MustCompile(fmt.Sprintf(`(?m)^\s*port\s*:\s*%d\s*$`, macOSDNSPort))
	resolverServer = regexp.MustCompile(`(?m)^\s*nameserver\[[0-9]+\]\s*:\s*(\S+)`)
)

type resolverOverride struct {
	done  <-chan struct{}
	check func() error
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
			if match[1] != "127.0.0.1" || !resolverPort.MatchString(block) {
				return false
			}
			count++
		}
	}
	return count == 1
}

func (c *controller) queryResolver(ctx context.Context, input string, args ...string) result {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return c.runCommand(ctx, input, scutil, args...)
}

func (c *controller) primaryNetworkService(ctx context.Context) string {
	state := c.queryResolver(ctx, "show State:/Network/Global/IPv4\n")
	match := primaryService.FindStringSubmatch(state.stdout)
	if state.code != 0 || len(match) != 2 {
		return ""
	}
	return match[1]
}

func (c *controller) openMacOSResolver(ctx context.Context) (*resolverOverride, error) {
	service := c.primaryNetworkService(ctx)
	if service == "" {
		return nil, errors.New("Could not identify the primary macOS network service")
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
	owner, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		cmd.Wait()
		cancel()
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
	check := func(startup bool) error {
		err := c.ensureResolver(owner, service, input, startup)
		if owner.Err() != nil && ctx.Err() == nil {
			return errors.New("macOS DNS override session ended")
		}
		return err
	}
	if err := check(true); err != nil {
		release()
		return nil, err
	}
	return &resolverOverride{done: done, check: func() error { return check(false) }, close: release}, nil
}

func (c *controller) ensureResolver(parent context.Context, service string, input io.Writer, startup bool) error {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	key := "Setup:/Network/Service/" + service + "/DNS"
	added, recovering := false, false
	for ctx.Err() == nil {
		current := c.primaryNetworkService(ctx)
		if current != "" && current != service {
			return errors.New("primary macOS network service changed")
		}
		if current == service {
			state := c.queryResolver(ctx, "show "+key+"\n")
			value := strings.TrimSpace(state.stdout)
			switch {
			case state.code != 0 || value == "":
				// An inconclusive read never authorizes a write.
			case value == "No such key":
				if !added && ctx.Err() == nil {
					// add is conditional, so a competing registration wins the race.
					if _, err := fmt.Fprintf(input, "d.init\nd.add ServerAddresses * 127.0.0.1\nd.add ServerPort # %d\nadd %s temporary\n", macOSDNSPort, key); err != nil {
						return fmt.Errorf("register temporary macOS DNS override: %w", err)
					}
					added = true
				}
			case startup && !added:
				return errors.New("The primary macOS service already has a DNS override")
			case !isSBMRegistration(value):
				return errors.New("conflicting macOS DNS configuration")
			default:
				dns := c.queryResolver(ctx, "", "--dns")
				if dns.code == 0 && hasOnlySBMDefaultDNS(dns.stdout) && ctx.Err() == nil {
					if recovering {
						fmt.Fprintln(c.errOut, "SBM macOS DNS override restored")
					}
					return nil
				}
			}
		}
		if !startup && !recovering {
			fmt.Fprintln(c.errOut, "SBM recovering macOS DNS override")
			recovering = true
		}
		if !pause(ctx, 200*time.Millisecond) {
			break
		}
	}
	if parent.Err() != nil {
		return parent.Err()
	}
	return errors.New("timed out waiting for macOS to select the SBM DNS resolver")
}

func isSBMRegistration(value string) bool {
	// scutil prints dictionaries in either key order.
	fields := strings.Join(strings.Fields(value), " ")
	const addresses = "ServerAddresses : <array> { 0 : 127.0.0.1 }"
	port := fmt.Sprintf("ServerPort : %d", macOSDNSPort)
	return fields == "<dictionary> { "+addresses+" "+port+" }" ||
		fields == "<dictionary> { "+port+" "+addresses+" }"
}
