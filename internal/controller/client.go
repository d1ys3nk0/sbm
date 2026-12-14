package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"time"
)

type statusReply struct {
	diagnostics
	Policy          string            `json:"policy"`
	DesiredPolicy   string            `json:"desired_policy"`
	LastProfile     string            `json:"last_profile"`
	LastPolicy      string            `json:"last_policy"`
	State           string            `json:"state"`
	Mode            string            `json:"mode"`
	Profile         string            `json:"profile"`
	DesiredProfile  string            `json:"desired_profile"`
	Health          string            `json:"health"`
	Error           string            `json:"error"`
	Details         map[string]string `json:"details"`
	OverrideChanged *bool             `json:"override_changed"`
	*ServerStatus
	Servers []server `json:"servers,omitempty"`
}

func (c *controller) request(ctx context.Context, req Request) (statusReply, error) {
	if err := privateDir(c.root); err != nil {
		return statusReply{}, err
	}
	// Status reads an immutable snapshot, even during a slow select or override.
	if req.Action == "status" {
		return c.requestLocked(ctx, req, nil)
	}
	control, err := lockFile(ctx, c.path("control.lock"), true)
	if err != nil {
		return statusReply{}, err
	}
	defer control.Close()
	return c.requestLocked(ctx, req, control)
}

func (c *controller) requestLocked(ctx context.Context, req Request, control *os.File) (statusReply, error) {
	// Legacy daemons ignore unknown JSON fields. Use new action names so
	// they reject a pair request instead of silently ignoring its policy.
	if c.configRoot != "" {
		switch req.Action {
		case "start":
			req.Action = "start-pair"
		case "toggle":
			req.Action = "toggle-pair"
		}
	}
	for _, socket := range []string{"foreground.sock", "control.sock"} {
		conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", filepath.Join(c.root, socket))
		if err != nil {
			continue
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
		if err := json.NewEncoder(conn).Encode(req); err != nil {
			return statusReply{}, err
		}
		if req.Action == "update-geoip" {
			control.Close()
		}
		var status statusReply
		if err := json.NewDecoder(conn).Decode(&status); err != nil {
			return statusReply{}, err
		}
		if req.Action != "status" && status.Error != "" {
			if (req.Action == "start-pair" || req.Action == "toggle-pair") && status.Error == "unsupported command" {
				return statusReply{}, errors.New("installed SBM service does not support profile and policy pairs; update the service")
			}
			return statusReply{}, errors.New(status.Error)
		}
		return status, nil
	}
	if req.Action == "update-geoip" {
		session, err := lockSession(ctx, c.root)
		if err != nil {
			return statusReply{}, err
		}
		defer session.Close()
		control.Close()
		return statusReply{}, c.updateIdleGeoIP(ctx, false)
	}
	if req.Action == "route-override" && req.RouteOverride != nil {
		changed, err := c.editStoppedRouteOverrides(ctx, *req.RouteOverride)
		return statusReply{OverrideChanged: &changed}, err
	}
	if req.Action != "status" && req.Action != "stop" {
		return statusReply{}, errors.New("Cannot contact the system SBM service")
	}
	var status Status
	var err error
	if req.Action == "status" {
		status, err = OfflineStatus(c.root)
	} else {
		status, err = StopOffline(ctx, c.root)
		if err == nil {
			err = c.recoverStopped()
		}
	}
	if err != nil {
		return statusReply{}, err
	}
	data, err := json.Marshal(status)
	if err != nil {
		return statusReply{}, err
	}
	var reply statusReply
	err = json.Unmarshal(data, &reply)
	return reply, err
}
