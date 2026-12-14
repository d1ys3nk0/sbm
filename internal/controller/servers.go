package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"sync/atomic"
)

const autoServer = "--auto"

var (
	serverIDPattern             = regexp.MustCompile(`^sub-[0-9a-f]{64}$`)
	errServerSelectionUncertain = errors.New("could not restore SBM server selection")
)

type server struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type ServerStatus struct {
	SelectionMode  string  `json:"selection_mode"`
	PinnedServer   *server `json:"pinned_server"`
	ActiveServer   *server `json:"active_server"`
	SelectionIssue string  `json:"selection_issue,omitempty"`
}

type serverSnapshot struct {
	diagnostics
	ServerStatus
	servers []server
	health  string
}

// Each worker attempt has its own channel. A request waiting for an old
// worker cannot be received by a replacement, even for the same profile.
type serverControl struct {
	requests  chan serverRequest
	overrides chan routeOverrideRequest
	done      chan struct{}
	snapshot  atomic.Pointer[serverSnapshot]
}

type serverRequest struct {
	id    string
	reply chan serverResponse
}

type serverResponse struct {
	status *ServerStatus
	err    error
}

func (d *daemon) handleServers(req Request) (Status, error) {
	d.mu.Lock()
	control := d.servers
	d.mu.Unlock()
	if control == nil {
		return Status{}, errors.New("No active subscription session")
	}
	snapshot := control.snapshot.Load()
	if snapshot == nil || snapshot.servers == nil {
		return Status{}, errors.New("No subscription server list is loaded for this session")
	}
	if req.Action == "servers" {
		return Status{ServerStatus: &snapshot.ServerStatus, Servers: snapshot.servers}, nil
	}
	if req.ServerID != autoServer && !serverIDPattern.MatchString(req.ServerID) {
		return Status{}, errors.New("Invalid subscription server ID")
	}
	request := serverRequest{id: req.ServerID, reply: make(chan serverResponse, 1)}
	select {
	case control.requests <- request:
	case <-control.done:
		return Status{}, errors.New("Subscription session ended before server selection")
	}
	// Once the worker accepts a request, it replies before leaving its loop.
	response := <-request.reply
	return Status{ServerStatus: response.status}, response.err
}

func printServers(out io.Writer, reply statusReply) {
	if reply.ServerStatus == nil {
		return
	}
	auto := "Auto"
	if reply.SelectionMode == "auto" {
		auto += " [selected]"
	}
	fmt.Fprintln(out, auto)
	for _, node := range reply.Servers {
		fmt.Fprintf(out, "%s\t%s", node.Label, node.ID)
		if reply.PinnedServer != nil && reply.PinnedServer.ID == node.ID {
			fmt.Fprint(out, " [pinned]")
		}
		if reply.ActiveServer != nil && reply.ActiveServer.ID == node.ID {
			fmt.Fprint(out, " [active]")
		}
		fmt.Fprintln(out)
	}
	if reply.SelectionIssue != "" {
		fmt.Fprintln(out, "Server issue:", reply.SelectionIssue)
	}
}

func printServerStatus(out io.Writer, status *ServerStatus) {
	if status == nil {
		return
	}
	fmt.Fprintln(out, "Server selection:", status.SelectionMode)
	if status.PinnedServer != nil {
		fmt.Fprintf(out, "Pinned server: %s (%s)\n", status.PinnedServer.Label, status.PinnedServer.ID)
	}
	if status.ActiveServer != nil {
		fmt.Fprintf(out, "Active server: %s (%s)\n", status.ActiveServer.Label, status.ActiveServer.ID)
	}
	if status.SelectionIssue != "" {
		fmt.Fprintln(out, "Server issue:", status.SelectionIssue)
	}
}

// sessionServers is owned by the session worker. Published snapshots are immutable.
type sessionServers struct {
	c       *controller
	control *serverControl
	proxy   proxyConfig
	path    string
	pin     string
	labels  map[string]string
	servers []server
}

type savedServerSelection struct {
	NodeID string `json:"node_id,omitempty"`
}

func readServerPin(path string) (string, error) {
	var saved *savedServerSelection
	err := readJSON(path, &saved)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || saved == nil || (saved.NodeID != "" && !serverIDPattern.MatchString(saved.NodeID)) {
		return "", errors.New("Could not read saved SBM server selection")
	}
	return saved.NodeID, nil
}

func (s *sessionServers) describe(id string) *server {
	if id == "" || id == unavailableNode {
		return nil
	}
	label := s.labels[id]
	if label == "" {
		label = id
	}
	return &server{ID: id, Label: label}
}

func (s *sessionServers) publish(active, issue string, d diagnostics) {
	status := ServerStatus{
		SelectionMode: "auto", ActiveServer: s.describe(active),
		PinnedServer: s.describe(s.pin), SelectionIssue: issue,
	}
	if s.pin != "" {
		status.SelectionMode = "manual"
	}
	if s.control != nil {
		health := "unknown"
		if issue != "" {
			health = "unhealthy"
		} else if active != "" {
			health = "healthy"
		}
		s.control.snapshot.Store(&serverSnapshot{diagnostics: d, ServerStatus: status, servers: s.servers, health: health})
	}
}

// setTraffic confirms the selector after an ambiguous API failure.
func (s *sessionServers) setTraffic(id string) error {
	err := s.c.selectNode(s.proxy.Secret, s.proxy.Traffic, id)
	if err != nil {
		if current, readErr := s.c.currentNode(s.proxy); readErr == nil && current == id {
			return nil
		}
	}
	return err
}

func (s *sessionServers) restoreTraffic(id string) error {
	if current, err := s.c.currentNode(s.proxy); err == nil && current == id {
		return nil
	}
	if err := s.setTraffic(id); err != nil {
		return errServerSelectionUncertain
	}
	return nil
}

func (s *sessionServers) savePin(id string) error {
	if id == s.pin {
		return nil
	}
	if replaced, err := replaceJSON(s.path, savedServerSelection{NodeID: id}); err != nil {
		if replaced {
			if restoreErr := writeJSON(s.path, savedServerSelection{NodeID: s.pin}); restoreErr != nil {
				return errors.Join(errors.New("Could not save SBM server selection"), errServerSelectionUncertain)
			}
		}
		return errors.New("Could not save SBM server selection")
	}
	s.pin = id
	return nil
}

func (s *sessionServers) selectServer(ctx context.Context, id string, h *healthCheck) error {
	if id == autoServer {
		return s.savePin("")
	}
	if !slices.Contains(s.proxy.Nodes, id) {
		return errors.New("Server is not in the active subscription")
	}
	healthy, err := s.c.checkNode(s.proxy.Secret, id, "requested", h)
	if err != nil {
		return err
	}
	if !healthy {
		return errors.New("Selected server failed the download check")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	previous, err := s.c.currentNode(s.proxy)
	if err != nil {
		return err
	}
	if previous != id {
		if err := s.setTraffic(id); err != nil {
			return errors.Join(err, s.restoreTraffic(previous))
		}
	}
	if err := s.savePin(id); err != nil {
		if previous != id {
			err = errors.Join(err, s.restoreTraffic(previous))
		}
		return err
	}
	return nil
}

func (s *sessionServers) checkPinned(h *healthCheck) (active, issue string, err error) {
	current, err := s.c.currentNode(s.proxy)
	if err != nil {
		return "", "Could not read the active SBM server", err
	}
	if current != s.pin && current != unavailableNode {
		if err := s.setTraffic(unavailableNode); err != nil {
			return "", "Could not block traffic before verifying the pinned server", errors.Join(err, errServerSelectionUncertain)
		}
		current = unavailableNode
	}
	missing := !slices.Contains(s.proxy.Nodes, s.pin)
	issue = "Pinned server is unavailable"
	if missing {
		issue = "Pinned server is missing from the subscription"
	} else {
		healthy, probeErr := s.c.checkNode(s.proxy.Secret, s.pin, "pinned", h)
		if healthy {
			if current == s.pin {
				return s.pin, "", nil
			}
			if err := s.setTraffic(s.pin); err == nil {
				return s.pin, "", nil
			} else {
				restoreErr := s.restoreTraffic(unavailableNode)
				h.Blocked = restoreErr == nil
				h.Reason = "Could not activate the pinned server"
				return "", issue, errors.Join(err, restoreErr)
			}
		}
		err = probeErr
	}
	if current != unavailableNode {
		if blockErr := s.setTraffic(unavailableNode); blockErr != nil {
			return "", issue, errors.Join(blockErr, errServerSelectionUncertain)
		}
	}
	h.Blocked = true
	return "", issue, err
}
