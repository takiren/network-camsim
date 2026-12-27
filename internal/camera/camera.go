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
// and its own RTSP server at "<ip>:554/stream1". [PortStrategy] (port mode)
// serves RTSP like path mode and gives every camera its own HTTP port.
//
// # ONVIF and snapshots
//
// Each camera also serves the ONVIF Device and Media services
// (internal/onvif) and a JPEG snapshot over HTTP. The per-camera handler does
// not depend on the mode: it serves the paths recorded in the [Endpoint]
// (ONVIFPath, SnapshotPath) and builds advertised URLs from it, so a
// Strategy only decides where it listens and which paths it uses. Path mode
// shares one HTTP server and routes "/onvif/<name>/..." and
// "/<name>/snapshot.jpg" to the camera; ip mode serves "/onvif/..." and
// "/snapshot.jpg" on the camera's own address, and port mode serves the same
// paths on the camera's own port. Authentication uses the
// camera's resolved credentials, like RTSP.
//
// # Faults
//
// Each camera has a fault state (internal/fault) that combines the scenario
// of its configuration, started when the camera is added, with the faults
// injected at run time. See fault.go for where it takes effect.
package camera

import (
	"context"
	"sync"
	"time"

	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/fault"
	"github.com/takiren/network-camsim/internal/media"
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
	cfg       config.ResolvedCamera
	source    *media.Source
	ownSource bool // true when source belongs solely to this camera
	snapshot  []byte

	faults *fault.State
	clock  fault.Clock
	ctx    context.Context // canceled when the camera is removed
	cancel context.CancelFunc
	wg     sync.WaitGroup // fault goroutines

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

// Snapshot returns the JPEG snapshot of the camera, or nil when it has none.
// For image directory sources this returns the currently active slide.
// The returned slice must not be modified.
func (c *Camera) Snapshot() []byte {
	if c.source != nil {
		if snap := c.source.Snapshot(); snap != nil {
			return snap
		}
	}
	return c.snapshot
}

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

// Info is a snapshot of a camera for status output and the Control API.
type Info struct {
	Name     string
	State    State
	Source   string
	Endpoint Endpoint
	Sessions int
	Config   config.ResolvedCamera
	// Faults are the faults in effect, with their remaining time.
	Faults []fault.Active
	// Scenario is the fault schedule, which started at ScenarioStart.
	Scenario      fault.Scenario
	ScenarioStart time.Time
}

// Info returns a snapshot of the camera.
func (c *Camera) Info() Info {
	sc, start := c.faults.Scenario()
	return Info{
		Name:          c.cfg.Name,
		State:         c.State(),
		Source:        c.cfg.Source,
		Endpoint:      c.Endpoint(),
		Sessions:      c.Sessions(),
		Config:        c.cfg,
		Faults:        c.faults.Active(),
		Scenario:      sc,
		ScenarioStart: start,
	}
}

func (c *Camera) setState(s State) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = s
}
