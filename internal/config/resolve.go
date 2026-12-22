package config

import (
	"errors"
	"fmt"
	"net/netip"

	"github.com/takiren/network-camsim/internal/fault"
)

// Errors reported (wrapped) by ValidateCameras and AssignONVIFPorts. They let callers such as the
// Control API map conflicts to a dedicated status code.
var (
	// ErrDuplicateName means two cameras resolve to the same name.
	ErrDuplicateName = errors.New("duplicate camera name")
	// ErrDuplicateIP means two cameras have the same fixed IP (ip mode).
	ErrDuplicateIP = errors.New("duplicate camera IP")
	// ErrDuplicatePort means two cameras have the same ONVIF port (port mode).
	ErrDuplicatePort = errors.New("duplicate camera ONVIF port")
	// ErrNoFreePort means network.port.onvif_ports has fewer ports than
	// there are cameras (port mode).
	ErrNoFreePort = errors.New("not enough ONVIF ports")
)

// Built-in device information used when neither defaults nor the camera set
// a field.
const (
	DefaultManufacturer = "CamSim"
	DefaultModel        = "VirtualCam-1"
	DefaultFirmware     = "0.1.0"
)

// ResolvedCamera is one camera with defaults merged in and every field
// decided, except the IP when it is assigned automatically and the ONVIF port
// until AssignONVIFPorts.
type ResolvedCamera struct {
	Name string
	// IP is the fixed address, or the zero netip.Addr when the address is
	// to be assigned from the pool. Fixed IPs are ignored outside ip mode.
	IP netip.Addr
	// ONVIFPort is the ONVIF/HTTP port of the camera in port mode: the fixed
	// one, or the one given by AssignONVIFPorts (0 before that). It is always
	// 0 in other modes.
	ONVIFPort int
	// Source is the key of the camera's source in Config.Sources.
	Source string
	Auth   Auth
	Device Device
	// Faults is the fault scenario started when the camera starts. The zero
	// value is an empty scenario.
	Faults fault.Scenario
}

// Auth is the effective authentication of a camera, shared by RTSP and ONVIF.
type Auth struct {
	// Enabled is false when authentication is disabled ("auth: none" or no
	// auth configured at all).
	Enabled  bool
	User     string
	Password string
}

// Device is the effective ONVIF device information of a camera.
type Device struct {
	Manufacturer string
	Model        string
	Firmware     string
	Serial       string
	HardwareID   string
}

// ResolveCameras expands every entry of c.Cameras (count), merges each camera
// with c.Defaults, validates the resulting set and, in port mode, assigns the
// ONVIF ports. Cameras are returned in
// file order. A problem with defaults.source is reported once rather than
// once per camera inheriting it.
func (c *Config) ResolveCameras() ([]ResolvedCamera, error) {
	var (
		cams    []ResolvedCamera
		errs    []error
		missing int // cameras without any source
	)
	defSrc := c.Defaults.Source
	switch {
	case defSrc == nil:
	case *defSrc == "":
		errs = append(errs, errors.New("defaults.source: must not be empty"))
	default:
		if _, ok := c.Sources[*defSrc]; !ok {
			errs = append(errs, fmt.Errorf("defaults.source: unknown source %q", *defSrc))
		}
	}
	if f := c.Defaults.Faults; f != nil {
		if err := f.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("defaults.faults: %w", err))
		}
	}
	for i, spec := range c.Cameras {
		names, err := ExpandNames(spec)
		if err != nil {
			errs = append(errs, fmt.Errorf("cameras[%d]: %w", i, err))
			continue
		}
		if len(names) > 1 && spec.IP != "" {
			errs = append(errs, fmt.Errorf("cameras[%d] (%s): ip cannot be combined with count > 1", i, spec.Name))
			continue
		}
		specs, err := c.ExpandSpec(spec, names)
		if err != nil {
			errs = append(errs, fmt.Errorf("cameras[%d]: %w", i, err))
			continue
		}
		if spec.Source == nil && (defSrc == nil || *defSrc == "") {
			missing += len(names)
		}
		for _, one := range specs {
			cam, err := c.resolveCamera(one.Name, one, false)
			if err != nil {
				errs = append(errs, fmt.Errorf("cameras[%d]: %w", i, err))
				continue
			}
			cams = append(cams, cam)
		}
	}
	if missing > 0 {
		errs = append(errs, fmt.Errorf("%d camera(s) have no source specified (set source or defaults.source)", missing))
	}
	if err := c.ValidateCameras(cams); err != nil {
		errs = append(errs, err)
	}
	if err := c.AssignONVIFPorts(cams); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return cams, nil
}

// ResolveCamera merges spec with c.Defaults and returns the camera named
// name. spec.Name and spec.Count are ignored: callers expand names first
// (ExpandNames for the configuration file, NextNames for "add"), then the
// spec (ExpandSpec). It checks everything that concerns this camera alone
// (name syntax, source reference, credentials, fixed IP inside the pool, fixed
// ONVIF port inside the range); checks across cameras are done by
// ValidateCameras, and automatic ports are assigned by AssignONVIFPorts.
func (c *Config) ResolveCamera(name string, spec CameraSpec) (ResolvedCamera, error) {
	return c.resolveCamera(name, spec, true)
}

// resolveCamera implements ResolveCamera. When checkInherited is false, a
// missing or unknown source inherited from defaults is not reported, because
// the caller (ResolveCameras) reports it once for all cameras.
func (c *Config) resolveCamera(name string, spec CameraSpec, checkInherited bool) (ResolvedCamera, error) {
	var errs []error
	if err := ValidateName(name); err != nil {
		errs = append(errs, err)
	}
	s := mergeSettings(c.Defaults, spec.CameraSettings)
	cam := ResolvedCamera{Name: name}

	checkSource := checkInherited || spec.Source != nil
	switch {
	case s.Source == nil || *s.Source == "":
		if checkSource {
			errs = append(errs, errors.New("no source specified (set source or defaults.source)"))
		}
	default:
		if _, ok := c.Sources[*s.Source]; !ok && checkSource {
			errs = append(errs, fmt.Errorf("unknown source %q", *s.Source))
		}
		cam.Source = *s.Source
	}

	if s.Auth != nil && !s.Auth.Disabled {
		cam.Auth = Auth{Enabled: true, User: deref(s.Auth.User), Password: deref(s.Auth.Password)}
		if cam.Auth.User == "" {
			errs = append(errs, errors.New("auth: user must not be empty (use \"auth: none\" to disable authentication)"))
		}
	}

	var d DeviceSpec
	if s.Device != nil {
		d = *s.Device
	}
	cam.Device = Device{
		Manufacturer: derefOr(d.Manufacturer, DefaultManufacturer),
		Model:        derefOr(d.Model, DefaultModel),
		Firmware:     derefOr(d.Firmware, DefaultFirmware),
		Serial:       derefOr(d.Serial, SerialNumber(name)),
		HardwareID:   derefOr(d.HardwareID, HardwareID(name)),
	}

	if s.Faults != nil {
		cam.Faults = *s.Faults
		// Faults inherited from defaults are checked once by Validate,
		// like defaults.source.
		if checkInherited || spec.Faults != nil {
			if err := cam.Faults.Validate(); err != nil {
				errs = append(errs, fmt.Errorf("faults: %w", err))
			}
		}
	}

	if spec.IP != "" {
		ip, err := netip.ParseAddr(spec.IP)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("invalid ip %q", spec.IP))
		case ip.Zone() != "":
			errs = append(errs, fmt.Errorf("invalid ip %q: zones are not allowed", spec.IP))
		default:
			ip = ip.Unmap()
			cam.IP = ip
			if c.Network.Mode == ModeIP {
				if pool, err := netip.ParsePrefix(c.Network.IP.Pool); err == nil && !pool.Contains(ip) {
					errs = append(errs, fmt.Errorf("ip %s is outside the pool %s", ip, pool))
				}
			}
		}
	}

	if err := c.checkFixedPorts(spec.ONVIFPort, 1); err != nil {
		errs = append(errs, err)
	}
	if c.Network.Mode == ModePort && spec.ONVIFPort != nil {
		cam.ONVIFPort = *spec.ONVIFPort
	}

	if err := errors.Join(errs...); err != nil {
		return ResolvedCamera{}, fmt.Errorf("camera %q: %w", name, err)
	}
	return cam, nil
}

// ValidateCameras checks constraints across cameras: names must be unique,
// and fixed IPs (ip mode) and ONVIF ports (port mode) must not be shared. For a run-time "add", pass
// the existing cameras together with the new ones.
func (c *Config) ValidateCameras(cams []ResolvedCamera) error {
	var errs []error
	names := make(map[string]struct{}, len(cams))
	ips := make(map[netip.Addr]string)
	for _, cam := range cams {
		if _, dup := names[cam.Name]; dup {
			errs = append(errs, fmt.Errorf("%w: %q", ErrDuplicateName, cam.Name))
		}
		names[cam.Name] = struct{}{}

		if c.Network.Mode != ModeIP || !cam.IP.IsValid() {
			continue
		}
		if other, dup := ips[cam.IP]; dup {
			errs = append(errs, fmt.Errorf("%w: %s is used by both %q and %q", ErrDuplicateIP, cam.IP, other, cam.Name))
			continue
		}
		ips[cam.IP] = cam.Name
	}
	if c.Network.Mode == ModePort {
		if err := checkDuplicatePorts(cams); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// mergeSettings deep-merges cam over def: maps are merged field by field,
// "auth: none" disables authentication, and faults are replaced as a
// whole.
func mergeSettings(def, cam CameraSettings) CameraSettings {
	return CameraSettings{
		Source: pick(cam.Source, def.Source),
		Auth:   mergeAuth(def.Auth, cam.Auth),
		Device: mergeDevice(def.Device, cam.Device),
		Faults: pick(cam.Faults, def.Faults),
	}
}

func mergeAuth(def, cam *AuthSpec) *AuthSpec {
	switch {
	case cam == nil:
		return def
	case cam.Disabled, def == nil, def.Disabled:
		return cam
	}
	return &AuthSpec{
		User:     pick(cam.User, def.User),
		Password: pick(cam.Password, def.Password),
	}
}

func mergeDevice(def, cam *DeviceSpec) *DeviceSpec {
	if cam == nil || def == nil {
		return pick(cam, def)
	}
	return &DeviceSpec{
		Manufacturer: pick(cam.Manufacturer, def.Manufacturer),
		Model:        pick(cam.Model, def.Model),
		Firmware:     pick(cam.Firmware, def.Firmware),
		Serial:       pick(cam.Serial, def.Serial),
		HardwareID:   pick(cam.HardwareID, def.HardwareID),
	}
}

// pick returns override when it is set, otherwise base.
func pick[T any](override, base *T) *T {
	if override != nil {
		return override
	}
	return base
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefOr(p *string, def string) string {
	if p == nil || *p == "" {
		return def
	}
	return *p
}
