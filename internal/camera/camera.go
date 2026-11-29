// Package camera implements the Camera Manager (docs/design.md, chapter 3):
// it owns the lifecycle of the virtual cameras, shares media sources between
// them and exposes each camera through an endpoint [Strategy].
//
// # Sources
//
// Streams are parsed once at startup ([LoadSources]). The playback clock of a
// source (a [media.Source]) is started lazily when the first camera using it
// is added and stopped when the last such camera is removed, so a source
// without cameras costs nothing. While a source runs, it ticks even if no
// client is watching; this keeps the timeline of every camera on the source
// identical and avoids start-up latency on PLAY.
//
// # Endpoints
//
// How a camera is reached is decided by a [Strategy]. [PathStrategy] (path
// mode) serves every camera on one RTSP server at "/<name>/stream1".
// [IPStrategy] (ip mode) gives every camera its own address (an IP alias)
// and its own RTSP server at "<ip>:554/stream1".
package camera

import (
	"sync"

	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/media"
	"github.com/takiren/network-camsim/internal/rtsp"
)

// State is the lifecycle state of a camera.
type State string

// Camera states.
const (
	// StateStarting: the camera is being attached to its endpoint.
	StateStarting State = "starting"
	// StateRunning: the camera serves clients.
	StateRunning State = "running"
	// StateStopping: the camera is being removed; its sessions are closing.
	StateStopping State = "stopping"
	// StateStopped: the camera has been removed.
	StateStopped State = "stopped"
)

// Camera is one virtual camera. Its methods are safe for concurrent use.
type Camera struct {
	cfg    config.ResolvedCamera
	source *media.Source

	mu    sync.RWMutex
	state State
	att   Attachment
}

// Name returns the camera name.
func (c *Camera) Name() string { return c.cfg.Name }

// Config returns the resolved settings of the camera.
func (c *Camera) Config() config.ResolvedCamera { return c.cfg }

// Source returns the shared media source the camera plays.
func (c *Camera) Source() *media.Source { return c.source }

// State returns the current lifecycle state.
func (c *Camera) State() State {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state
}

// Endpoint returns where the camera is reached. It is the zero Endpoint
// until the camera is attached.
func (c *Camera) Endpoint() Endpoint {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.att == nil {
		return Endpoint{}
	}
	return c.att.Endpoint()
}

// Sessions returns the number of RTSP sessions of the camera.
func (c *Camera) Sessions() int {
	c.mu.RLock()
	att := c.att
	c.mu.RUnlock()
	if att == nil {
		return 0
	}
	return att.Sessions()
}

// NewSessionHook returns the hook applied to a new RTSP session of the
// camera, or nil for none. Strategies pass it to [rtsp.Mount]. It is the
// attachment point for fault injection (#12); for now it returns nil.
func (c *Camera) NewSessionHook(rtsp.SessionInfo) rtsp.SessionHook { return nil }

// Info is a snapshot of a camera for status output and the Control API.
type Info struct {
	Name     string
	State    State
	Source   string
	Endpoint Endpoint
	Sessions int
	Config   config.ResolvedCamera
}

// Info returns a snapshot of the camera.
func (c *Camera) Info() Info {
	return Info{
		Name:     c.cfg.Name,
		State:    c.State(),
		Source:   c.cfg.Source,
		Endpoint: c.Endpoint(),
		Sessions: c.Sessions(),
		Config:   c.cfg,
	}
}

func (c *Camera) setState(s State) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = s
}
