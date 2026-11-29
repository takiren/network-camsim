package api

import "time"

// Status is the body of GET /api/v1/status.
type Status struct {
	// Version is the daemon's build version.
	Version string `json:"version"`
	// Mode is the network mode (network.mode).
	Mode string `json:"mode"`
	// API is the configured listen address of the Control API (api.listen).
	API string `json:"api"`
	// StartedAt is when the daemon started.
	StartedAt time.Time `json:"started_at"`
	// UptimeSeconds is the time since StartedAt, in seconds.
	UptimeSeconds float64 `json:"uptime_seconds"`
	// Summary counts the cameras by state.
	Summary Summary `json:"summary"`
	// Cameras lists every camera in the order they were added.
	Cameras []Camera `json:"cameras"`
}

// Summary aggregates the cameras of a [Status].
type Summary struct {
	Cameras  int `json:"cameras"`
	Running  int `json:"running"`
	Sessions int `json:"sessions"`
}

// Camera is one camera in a listing.
type Camera struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Source string `json:"source"`
	// Address is the host clients use to reach the camera. When the daemon
	// does not advertise a host (path mode without advertise_host), it is
	// derived from the Host header of the API request.
	Address string `json:"address"`
	// RTSPURL is the stream URL (without credentials).
	RTSPURL string `json:"rtsp_url"`
	// Clients is the number of RTSP sessions.
	Clients int `json:"clients"`
}

// CameraDetail is the body of GET /api/v1/cameras/{name}: the listing entry
// plus the effective (merged) settings.
type CameraDetail struct {
	Camera
	// IP is the fixed IP from the configuration, if any.
	IP     string `json:"ip,omitempty"`
	Auth   Auth   `json:"auth"`
	Device Device `json:"device"`
}

// Auth is the effective authentication of a camera.
type Auth struct {
	Enabled  bool   `json:"enabled"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
}

// Device is the effective device information of a camera.
type Device struct {
	Manufacturer string `json:"manufacturer"`
	Model        string `json:"model"`
	Firmware     string `json:"firmware"`
	Serial       string `json:"serial"`
	HardwareID   string `json:"hardware_id"`
}

// CameraList is the body of GET /api/v1/cameras and of the response to
// POST /api/v1/cameras (the cameras that were added).
type CameraList struct {
	Cameras []Camera `json:"cameras"`
}

// Removed is the body of the response to DELETE /api/v1/cameras/{name} and
// DELETE /api/v1/cameras?match=<glob>.
type Removed struct {
	Removed []string `json:"removed"`
}

// Error is the body of every error response.
type Error struct {
	Error string `json:"error"`
	// Removed lists the cameras that were removed anyway when
	// DELETE /api/v1/cameras?match=<glob> fails part way.
	Removed []string `json:"removed,omitempty"`
}
