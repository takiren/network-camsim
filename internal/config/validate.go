package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strconv"
)

// Validate checks the whole configuration, including every camera (via
// ResolveCameras). It expects defaults to be applied, as Parse and Load do.
// All problems found are returned together, joined with errors.Join.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	if c.Version != Version {
		add("version: must be %d, got %d", Version, c.Version)
	}

	if err := validateHostPort(c.API.Listen); err != nil {
		add("api.listen: %v", err)
	} else {
		c.checkAPIPortConflict(add)
	}

	switch c.Network.Mode {
	case ModeIP:
		c.validateIPNetwork(add)
		if c.RTSP.Port == c.ONVIF.Port {
			add("rtsp.port and onvif.port must differ, both are %d", c.RTSP.Port)
		}
	case ModePath:
		if c.Network.Path.RTSPPort == c.Network.Path.ONVIFPort {
			add("network.path.rtsp_port and network.path.onvif_port must differ, both are %d", c.Network.Path.RTSPPort)
		}
	case ModePort:
		// The whole range is off limits, not only the ports in use, since
		// cameras can be added at run time.
		if r, err := ParsePortRange(c.Network.Port.ONVIFPorts); err != nil {
			add("network.port.onvif_ports: %v", err)
		} else if p := c.Network.Path.RTSPPort; r.Contains(p) {
			add("network.path.rtsp_port: %d is inside network.port.onvif_ports %s: move one of them", p, r)
		}
	default:
		add("network.mode: must be one of %s, %s, %s; got %q", ModeIP, ModePath, ModePort, c.Network.Mode)
	}
	checkPort(add, "network.path.rtsp_port", c.Network.Path.RTSPPort)
	checkPort(add, "network.path.onvif_port", c.Network.Path.ONVIFPort)

	checkPort(add, "rtsp.port", c.RTSP.Port)
	if p := c.RTSP.UDPRTPPort; p < 1 || p > 65534 {
		add("rtsp.udp_rtp_port: must be between 1 and 65534 (RTCP uses +1), got %d", p)
	}
	if len(c.RTSP.Transports) == 0 {
		add("rtsp.transports: must not be empty")
	}
	for i, t := range c.RTSP.Transports {
		if t != TransportTCP && t != TransportUDP {
			add("rtsp.transports[%d]: must be %s or %s, got %q", i, TransportTCP, TransportUDP, t)
		} else if slices.Index(c.RTSP.Transports, t) != i {
			add("rtsp.transports[%d]: duplicate %q", i, t)
		}
	}

	checkPort(add, "onvif.port", c.ONVIF.Port)
	if c.ONVIF.AuthTimeTolerance < 0 {
		add("onvif.auth_time_tolerance: must not be negative, got %s", c.ONVIF.AuthTimeTolerance)
	}

	names := make([]string, 0, len(c.Sources))
	for name := range c.Sources {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s := c.Sources[name]
		if err := ValidateName(name); err != nil {
			add("sources: %v", err)
		}
		switch {
		case s.File == "" && s.Dir == "":
			add("sources.%s: must set either file or dir", name)
		case s.File != "" && s.Dir != "":
			add("sources.%s: file and dir are mutually exclusive", name)
		case s.File != "":
			if s.Interval != 0 {
				add("sources.%s.interval: only valid with dir", name)
			}
			if s.Order != "" {
				add("sources.%s.order: only valid with dir", name)
			}
		case s.Dir != "":
			if s.Snapshot != "" {
				add("sources.%s.snapshot: cannot be set with dir", name)
			}
			if s.Interval <= 0 {
				add("sources.%s.interval: must be positive, got %s", name, s.Interval)
			}
			if s.Order != OrderRandom && s.Order != OrderSequential {
				add("sources.%s.order: must be %s or %s, got %q", name, OrderRandom, OrderSequential, s.Order)
			}
		}
		if s.FPS <= 0 {
			add("sources.%s.fps: must be positive, got %v", name, s.FPS)
		}
	}

	// ResolveCameras also checks defaults.source.
	if _, err := c.ResolveCameras(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (c *Config) validateIPNetwork(add func(string, ...any)) {
	n := c.Network.IP
	if n.Interface == "" {
		add("network.ip.interface: must not be empty")
	}
	pool, err := netip.ParsePrefix(n.Pool)
	if err != nil {
		add("network.ip.pool: %v", err)
		return
	}
	if pool != pool.Masked() {
		add("network.ip.pool: %s has host bits set (did you mean %s?)", pool, pool.Masked())
	}
	if n.PrefixLen < 1 || n.PrefixLen > pool.Addr().BitLen() {
		add("network.ip.prefix_len: must be between 1 and %d, got %d", pool.Addr().BitLen(), n.PrefixLen)
	} else if n.PrefixLen > pool.Bits() {
		// Aliases must be on a network that contains the whole pool,
		// otherwise some camera IPs would end up on another subnet.
		add("network.ip.prefix_len: %d is narrower than the pool %s", n.PrefixLen, pool)
	}
}

// checkAPIPortConflict reports api.listen sharing a TCP port with the camera
// servers on an overlapping address. Different addresses on the same port
// (e.g. API on 172.30.0.10:80, cameras on 172.30.1.x:80) are fine. It expects
// api.listen to be a valid host:port.
func (c *Config) checkAPIPortConflict(add func(string, ...any)) {
	host, portStr, _ := net.SplitHostPort(c.API.Listen)
	port, _ := strconv.Atoi(portStr)
	apiAddr, apiErr := netip.ParseAddr(host)
	apiAny := host == "" || (apiErr == nil && apiAddr.IsUnspecified())

	type namedPort struct {
		field string
		port  int
	}
	var (
		overlaps bool
		ports    []namedPort
	)
	switch c.Network.Mode {
	case ModeIP:
		pool, err := netip.ParsePrefix(c.Network.IP.Pool)
		overlaps = apiAny || (apiErr == nil && err == nil && pool.Contains(apiAddr.Unmap()))
		ports = []namedPort{{"rtsp.port", c.RTSP.Port}, {"onvif.port", c.ONVIF.Port}}
	case ModePath, ModePort: // port mode listens on network.path.listen_host too
		lh := c.Network.Path.ListenHost
		lhAddr, lhErr := netip.ParseAddr(lh)
		overlaps = apiAny || lh == "" || (lhErr == nil && lhAddr.IsUnspecified()) || host == lh ||
			(apiErr == nil && lhErr == nil && apiAddr.Unmap() == lhAddr.Unmap())
		ports = []namedPort{{"network.path.rtsp_port", c.Network.Path.RTSPPort}}
		if c.Network.Mode == ModePath {
			ports = append(ports, namedPort{"network.path.onvif_port", c.Network.Path.ONVIFPort})
		}
	}
	if !overlaps {
		return
	}
	for _, p := range ports {
		if p.port == port {
			add("api.listen: port %d conflicts with %s", port, p.field)
		}
	}
	if r, ok := c.portRange(); ok && r.Contains(port) {
		add("api.listen: port %d is inside network.port.onvif_ports %s: move one of them", port, r)
	}
}

func checkPort(add func(string, ...any), field string, p int) {
	if p < 1 || p > 65535 {
		add("%s: must be between 1 and 65535, got %d", field, p)
	}
}

func validateHostPort(s string) error {
	_, port, err := net.SplitHostPort(s)
	if err != nil {
		return err
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("invalid port %q", port)
	}
	return nil
}
