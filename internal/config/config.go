// Package config loads, merges, expands and validates the camsim
// configuration file (docs/design.md, chapter 10).
//
// The typical flow is:
//
//	cfg, err := config.Load("camsim.yaml") // decode, apply defaults, validate
//	cams, err := cfg.ResolveCameras()      // expand count, merge with defaults
//
// Cameras added at run time (CLI "add", Control API) reuse the same building
// blocks: NextNames to pick names, Config.ResolveCamera to merge one camera
// with the defaults, Config.ValidateCameras to check the whole set and
// Config.AssignONVIFPorts to pick ports (port mode).
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/takiren/network-camsim/internal/fault"
)

// Version is the only supported value of the top-level "version" field.
const Version = 1

// Network modes (design 4.1).
const (
	ModeIP   = "ip"
	ModePath = "path"
	ModePort = "port"
)

// RTSP transports.
const (
	TransportTCP = "tcp"
	TransportUDP = "udp"
)

// Config is the whole configuration file. After Parse or Load, every omitted
// global setting holds its default value; values written explicitly, even 0
// or "", are kept and validated as written. Camera-level settings are kept as
// written; use ResolveCameras or ResolveCamera to obtain merged cameras.
type Config struct {
	Version  int               `yaml:"version"`
	API      API               `yaml:"api"`
	Network  Network           `yaml:"network"`
	RTSP     RTSP              `yaml:"rtsp"`
	ONVIF    ONVIF             `yaml:"onvif"`
	Sources  map[string]Source `yaml:"sources"`
	Defaults CameraSettings    `yaml:"defaults"`
	Cameras  []CameraSpec      `yaml:"cameras"`
}

// API configures the Control API server.
type API struct {
	// Listen is the host:port the REST API listens on. Default 127.0.0.1:9000
	// (local only: the API has no authentication and returns passwords).
	Listen string `yaml:"listen"`
}

// Network configures how cameras are exposed (design chapter 4).
type Network struct {
	// Mode is one of ModeIP, ModePath or ModePort. Default ModePath.
	Mode string      `yaml:"mode"`
	IP   IPNetwork   `yaml:"ip"`
	Path PathNetwork `yaml:"path"`
	Port PortNetwork `yaml:"port"`
}

// IPNetwork holds the settings of the "ip" mode.
type IPNetwork struct {
	// Interface is the network interface IP aliases are added to. Default eth0.
	Interface string `yaml:"interface"`
	// Pool is the CIDR camera IPs are taken from. Default 172.30.1.0/24.
	Pool string `yaml:"pool"`
	// PrefixLen is the prefix length given to each alias. Default 16.
	PrefixLen int `yaml:"prefix_len"`
}

// PathNetwork holds the settings of the "path" mode. The "port" mode uses them
// too, except ONVIFPort.
type PathNetwork struct {
	// ListenHost is the address the shared servers bind to. Default 0.0.0.0.
	ListenHost string `yaml:"listen_host"`
	// AdvertiseHost overrides the host used in advertised URLs. When empty
	// the host is taken from the request's Host header.
	AdvertiseHost string `yaml:"advertise_host"`
	// RTSPPort is the shared RTSP port. Default 8554.
	RTSPPort int `yaml:"rtsp_port"`
	// ONVIFPort is the shared ONVIF/HTTP port (path mode only). Default 8080.
	ONVIFPort int `yaml:"onvif_port"`
}

// defaultONVIFPorts is the default of PortNetwork.ONVIFPorts.
const defaultONVIFPorts = "18001-18999"

// PortNetwork holds the settings of the "port" mode, which also uses
// PathNetwork.
type PortNetwork struct {
	// ONVIFPorts is the range ("FIRST-LAST") the ONVIF/HTTP ports of the
	// cameras are taken from. Default 18001-18999.
	ONVIFPorts string `yaml:"onvif_ports"`
}

// RTSP configures the RTSP servers.
type RTSP struct {
	// Port is the RTSP port used in ip mode. Default 554.
	Port int `yaml:"port"`
	// UDPRTPPort is the server RTP port for UDP transport; RTCP uses +1.
	// Default 8000.
	UDPRTPPort int `yaml:"udp_rtp_port"`
	// Transports lists the enabled transports. Default [tcp, udp].
	Transports []string `yaml:"transports"`
}

// ONVIF configures the ONVIF servers.
type ONVIF struct {
	// Port is the ONVIF/HTTP port used in ip mode. Default 80.
	Port int `yaml:"port"`
	// Discovery enables WS-Discovery.
	Discovery bool `yaml:"discovery"`
	// AuthTimeTolerance is the accepted clock skew of WS-Security Created
	// timestamps. Default 5m; 0 accepts no skew at all.
	AuthTimeTolerance time.Duration `yaml:"auth_time_tolerance"`
}

// Order values for image directory sources.
const (
	OrderRandom     = "random"
	OrderSequential = "sequential"
)

// DefaultImageInterval is the default slide duration of an image directory
// source when omitted.
const DefaultImageInterval = 5 * time.Second

// DefaultImageFPS is the default RTSP frame rate of an image directory source
// when omitted.
const DefaultImageFPS = 1

// Source is a media source: either an H.264 Annex-B elementary stream (File)
// or a directory of JPEG images served as MJPEG and dynamic snapshots (Dir).
// File and Dir are mutually exclusive.
type Source struct {
	// File is the H.264 Annex-B elementary stream. Relative paths are
	// resolved against the configuration file's directory by Load.
	File string `yaml:"file,omitempty"`
	// Dir is a directory of JPEG images (.jpg/.jpeg) played as an MJPEG
	// slideshow and returned as dynamic snapshots. Relative paths are
	// resolved against the configuration file's directory by Load.
	Dir string `yaml:"dir,omitempty"`
	// FPS is the playback frame rate. Required for File sources; defaults
	// to DefaultImageFPS (1) for Dir sources when omitted.
	FPS float64 `yaml:"fps"`
	// Interval is how long each image is shown for a Dir source (e.g. "5s").
	// Defaults to DefaultImageInterval (5s) when omitted.
	Interval time.Duration `yaml:"interval,omitempty"`
	// Order controls how images in Dir are picked: OrderRandom (default) or
	// OrderSequential.
	Order string `yaml:"order,omitempty"`
	// Snapshot is the JPEG returned as snapshot (File sources only). Default:
	// File with its extension replaced by ".jpg".
	Snapshot string `yaml:"snapshot,omitempty"`
}

// CameraSettings are the per-camera settings that can be given both in
// "defaults" and on each camera. A nil field means "not specified", so the
// value is inherited from defaults during merging.
type CameraSettings struct {
	// Source is the name of an entry in Config.Sources.
	Source *string `yaml:"source,omitempty"`
	// Auth holds credentials, or "auth: none" to disable authentication.
	Auth *AuthSpec `yaml:"auth,omitempty"`
	// Device overrides the ONVIF device information.
	Device *DeviceSpec `yaml:"device,omitempty"`
	// Faults is the fault scenario (design 8.3). It is merged as a single
	// value: a camera's faults replace the defaults' faults as a whole.
	Faults *fault.Scenario `yaml:"faults,omitempty"`
}

// CameraSpec is one element of "cameras" as written in the file (or sent to
// the Control API). It may expand into several cameras through Count.
type CameraSpec struct {
	// Name is the camera name, or the name prefix when Count is set.
	Name string `yaml:"name"`
	// Count expands the spec into Name-01 .. Name-<Count> when set.
	Count *int `yaml:"count,omitempty"`
	// IP is a fixed address inside the pool (ip mode only). Empty means
	// the address is assigned automatically.
	IP string `yaml:"ip,omitempty"`
	// ONVIFPort is a fixed ONVIF/HTTP port inside network.port.onvif_ports
	// (port mode only, ignored otherwise). With Count, the cameras get
	// consecutive ports starting here. Nil means the port is assigned
	// automatically.
	ONVIFPort *int `yaml:"onvif_port,omitempty"`

	CameraSettings `yaml:",inline"`
}

// Parse decodes a configuration document, fills in defaults and validates
// it, including every camera. Unknown fields are rejected. All validation
// problems are reported together (joined with errors.Join). Relative paths
// are kept as written.
func Parse(data []byte) (*Config, error) {
	return parse(data, "")
}

// Load reads the file at path and parses it like Parse. Relative source and
// snapshot paths are resolved against the directory of path and made
// absolute, so they do not depend on the working directory (and the exported
// configuration can be loaded from anywhere).
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	cfg, err := parse(data, dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func parse(data []byte, dir string) (*Config, error) {
	// Decode onto a Config pre-filled with the defaults, so omitted fields
	// keep their default while explicitly written values (including 0 or "")
	// are kept as written and then validated.
	cfg := defaultConfig()
	if err := yaml.UnmarshalWithOptions(data, &cfg, yaml.DisallowUnknownField()); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if isEmptyDocument(data) {
		// goccy/go-yaml zeroes the target for an empty (or null) document.
		cfg = defaultConfig()
	}
	if dir != "" {
		cfg.resolvePaths(dir)
	}
	cfg.fillSourceDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return &cfg, nil
}

// defaultConfig returns a Config holding the default of every global setting.
func defaultConfig() Config {
	return Config{
		API: API{Listen: "127.0.0.1:9000"},
		Network: Network{
			Mode: ModePath,
			IP:   IPNetwork{Interface: "eth0", Pool: "172.30.1.0/24", PrefixLen: 16},
			Path: PathNetwork{ListenHost: "0.0.0.0", RTSPPort: 8554, ONVIFPort: 8080},
			Port: PortNetwork{ONVIFPorts: defaultONVIFPorts},
		},
		RTSP:  RTSP{Port: 554, UDPRTPPort: 8000, Transports: []string{TransportTCP, TransportUDP}},
		ONVIF: ONVIF{Port: 80, AuthTimeTolerance: 5 * time.Minute},
	}
}

func isEmptyDocument(data []byte) bool {
	var v any
	return yaml.Unmarshal(data, &v) == nil && v == nil
}

func (c *Config) resolvePaths(dir string) {
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	for name, s := range c.Sources {
		s.File = abs(s.File)
		s.Dir = abs(s.Dir)
		s.Snapshot = abs(s.Snapshot)
		c.Sources[name] = s
	}
}

// DefaultSnapshotPath returns the snapshot path used when a source does not
// set one: file with its extension replaced by ".jpg".
func DefaultSnapshotPath(file string) string {
	return file[:len(file)-len(filepath.Ext(file))] + ".jpg"
}

// fillSourceDefaults derives omitted snapshot paths for File sources and
// default fps/interval/order for Dir sources.
func (c *Config) fillSourceDefaults() {
	for name, s := range c.Sources {
		if s.File != "" && s.Snapshot == "" {
			s.Snapshot = DefaultSnapshotPath(s.File)
		}
		if s.Dir != "" && s.File == "" {
			if s.FPS == 0 {
				s.FPS = DefaultImageFPS
			}
			if s.Interval == 0 {
				s.Interval = DefaultImageInterval
			}
			if s.Order == "" {
				s.Order = OrderRandom
			}
		}
		c.Sources[name] = s
	}
}

// AuthSpec is the authentication setting of a camera or of defaults. In YAML
// it is either a mapping with user/password or the scalar "none", which
// disables authentication (Disabled is set).
type AuthSpec struct {
	// Disabled is true for "auth: none".
	Disabled bool `yaml:"-"`
	// User is the user name shared by RTSP and ONVIF.
	User *string `yaml:"user,omitempty"`
	// Password is the password shared by RTSP and ONVIF.
	Password *string `yaml:"password,omitempty"`
}

const authNone = "none"

// UnmarshalYAML implements yaml.InterfaceUnmarshaler.
func (a *AuthSpec) UnmarshalYAML(unmarshal func(any) error) error {
	var s string
	if err := unmarshal(&s); err == nil {
		if s != authNone {
			return fmt.Errorf("auth: scalar value must be %q, got %q", authNone, s)
		}
		*a = AuthSpec{Disabled: true}
		return nil
	}
	type plain AuthSpec
	var p plain
	if err := unmarshal(&p); err != nil {
		return err
	}
	*a = AuthSpec(p)
	return nil
}

// MarshalYAML implements yaml.InterfaceMarshaler.
func (a AuthSpec) MarshalYAML() (any, error) {
	if a.Disabled {
		return authNone, nil
	}
	type plain AuthSpec
	return plain(a), nil
}

// DeviceSpec is the ONVIF device information. Omitted fields are inherited
// from defaults; Serial and HardwareID are generated from the camera name
// when still empty after merging.
type DeviceSpec struct {
	Manufacturer *string `yaml:"manufacturer,omitempty"`
	Model        *string `yaml:"model,omitempty"`
	Firmware     *string `yaml:"firmware,omitempty"`
	Serial       *string `yaml:"serial,omitempty"`
	HardwareID   *string `yaml:"hardware_id,omitempty"`
}
