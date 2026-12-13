package controller

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const routeProbeTimeout = 5 * time.Second

var dnsLabel = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type probeTarget struct {
	host string
	port uint16
}

func parseProbeTarget(args []string) (probeTarget, error) {
	if len(args) != 1 && (len(args) != 3 || args[1] != "--port") {
		return probeTarget{}, ErrUsage
	}
	host, port := args[0], uint64(443)
	if _, err := netip.ParseAddr(host); err != nil {
		name := strings.TrimSuffix(host, ".")
		if len(name) > 253 {
			return probeTarget{}, ErrUsage
		}
		for label := range strings.SplitSeq(name, ".") {
			if !dnsLabel.MatchString(label) {
				return probeTarget{}, ErrUsage
			}
		}
	}
	if len(args) == 3 {
		var err error
		port, err = strconv.ParseUint(args[2], 10, 16)
		if err != nil || port == 0 {
			return probeTarget{}, ErrUsage
		}
	}
	return probeTarget{host: host, port: uint16(port)}, nil
}

type probeConnection struct {
	Metadata struct {
		Network         string
		SourceIP        netip.Addr
		SourcePort      json.RawMessage
		DestinationIP   netip.Addr
		DestinationPort json.RawMessage
		Host            string
	}
	Chains []string
	Rule   string
}

func (flow probeConnection) matches(source, destination netip.AddrPort, host string) bool {
	m := flow.Metadata
	// Some sing-box versions encode ports as strings, others as numbers.
	if m.Network != "tcp" || m.SourceIP.Unmap().WithZone("") != source.Addr().Unmap().WithZone("") ||
		strings.Trim(string(m.SourcePort), `"`) != strconv.Itoa(int(source.Port())) ||
		strings.Trim(string(m.DestinationPort), `"`) != strconv.Itoa(int(destination.Port())) {
		return false
	}
	// Sniffing can replace the original IP with the hostname in the record.
	return m.DestinationIP.Unmap().WithZone("") == destination.Addr().Unmap().WithZone("") ||
		(host != "" && strings.EqualFold(strings.TrimSuffix(m.Host, "."), host))
}

func (c *controller) probeRoute(ctx context.Context, target probeTarget, apiURL string) error {
	ctx, cancel := context.WithTimeout(ctx, routeProbeTimeout)
	defer cancel()
	generation, err := c.active()
	if err != nil {
		return err
	}
	if generation == "" {
		return errors.New("No active SBM session. Start a profile before probing a route")
	}
	var config struct {
		Experimental struct {
			ClashAPI struct{ Secret string } `json:"clash_api"`
		}
		Outbounds []struct{ Type, Tag string }
	}
	if err := readJSON(c.path(generation), &config); err != nil || config.Experimental.ClashAPI.Secret == "" {
		return errors.New("Could not read the active SBM routing configuration")
	}
	ip, err := netip.ParseAddr(target.host)
	var hostname string
	if err != nil {
		addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", target.host)
		if err != nil {
			return fmt.Errorf("Could not resolve %s: %w", target.host, err)
		}
		if len(addresses) == 0 {
			return fmt.Errorf("No IP address for %s", target.host)
		}
		ip, hostname = addresses[0], strings.TrimSuffix(target.host, ".")
	}
	destination := netip.AddrPortFrom(ip.Unmap(), target.port)
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", destination.String())
	if err != nil {
		return fmt.Errorf("Could not determine the SBM route to %s: %w", destination, err)
	}
	defer conn.Close()
	if hostname != "" && target.port == 443 {
		// Sniff the same hostname as a typical HTTPS connection. No HTTP request is sent.
		go func() {
			_ = tls.Client(conn, &tls.Config{ServerName: hostname}).HandshakeContext(ctx)
		}()
	}

	source := conn.LocalAddr().(*net.TCPAddr).AddrPort()
	flow, err := observeProbe(ctx, apiURL, config.Experimental.ClashAPI.Secret, source, destination, hostname)
	current, activeErr := c.active()
	if activeErr != nil || current != generation {
		return errors.New("The active SBM session changed during the probe. Run it again")
	}
	if err != nil {
		return fmt.Errorf("Could not determine the SBM route to %s: %w", destination, err)
	}
	// sing-box reports the actual outbound first, followed by its selectors.
	leaf := flow.Chains[0]
	var verdict string
	for _, outbound := range config.Outbounds {
		if outbound.Tag != leaf {
			continue
		}
		switch outbound.Type {
		case "direct":
			verdict = "direct"
		case "block":
			verdict = "blocked"
		case "", "selector", "urltest", "dns":
		default:
			verdict = "proxied"
		}
		break
	}
	if verdict == "" {
		return fmt.Errorf("Could not classify the observed SBM outbound %q for %s", leaf, destination)
	}
	profile, _, _ := strings.Cut(generation, ".")
	slices.Reverse(flow.Chains)
	_, err = fmt.Fprintf(c.out, "Route: %s\nTarget: %s\nDestination: %s (TCP)\nProfile: %s\nOutbound: %s\n",
		verdict, target.host, destination, profile, strings.Join(flow.Chains, " -> "))
	if err == nil && c.configRoot != "" {
		saved, e := readPreferences(c.root)
		if e != nil {
			return e
		}
		if saved.Profile == profile {
			_, err = fmt.Fprintf(c.out, "Policy: %s\n", saved.Policy)
		}
	}
	if err == nil && flow.Rule != "" {
		_, err = fmt.Fprintf(c.out, "Rule: %s\n", flow.Rule)
	}
	return err
}

func observeProbe(ctx context.Context, apiURL, secret string, source, destination netip.AddrPort, hostname string) (probeConnection, error) {
	transport := &http.Transport{} // Connect to loopback without using proxy environment variables.
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/connections", nil)
	if err != nil {
		return probeConnection{}, errors.New("Invalid SBM connection API address")
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	for ctx.Err() == nil {
		response, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return probeConnection{}, errors.New("Could not reach the SBM connection API")
		}
		var snapshot struct{ Connections []probeConnection }
		err = json.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(&snapshot)
		response.Body.Close()
		if ctx.Err() != nil {
			break
		}
		if response.StatusCode != http.StatusOK || err != nil {
			return probeConnection{}, errors.New("Could not read the SBM connection snapshot")
		}
		for _, flow := range snapshot.Connections {
			if len(flow.Chains) > 0 && flow.matches(source, destination, hostname) {
				return flow, nil
			}
		}
		pause(ctx, 25*time.Millisecond)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return probeConnection{}, ctx.Err()
	}
	return probeConnection{}, errors.New("No matching connection was observed by sing-box")
}
