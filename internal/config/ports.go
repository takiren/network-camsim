package config

import (
	"fmt"
	"strconv"
	"strings"
)

// PortRange is an inclusive range of TCP ports.
type PortRange struct {
	First, Last int
}

// ParsePortRange parses "FIRST-LAST" (e.g. "18001-18999") or a single port.
func ParsePortRange(s string) (PortRange, error) {
	first, last, isRange := strings.Cut(s, "-")
	if !isRange {
		last = first
	}
	var r PortRange
	for _, p := range []struct {
		text string
		dst  *int
	}{{first, &r.First}, {last, &r.Last}} {
		n, err := strconv.ParseUint(strings.TrimSpace(p.text), 10, 16)
		if err != nil || n == 0 {
			return PortRange{}, fmt.Errorf("invalid port range %q: want FIRST-LAST with ports between 1 and 65535, e.g. %s", s, defaultONVIFPorts)
		}
		*p.dst = int(n)
	}
	if r.First > r.Last {
		return PortRange{}, fmt.Errorf("invalid port range %q: the first port is larger than the last (did you mean %d-%d?)", s, r.Last, r.First)
	}
	return r, nil
}

// Contains reports whether p is in the range.
func (r PortRange) Contains(p int) bool { return p >= r.First && p <= r.Last }

// Len returns the number of ports in the range.
func (r PortRange) Len() int { return r.Last - r.First + 1 }

// String returns the range as "FIRST-LAST".
func (r PortRange) String() string { return fmt.Sprintf("%d-%d", r.First, r.Last) }

// portRange returns network.port.onvif_ports. ok is false outside port mode
// and when the range is malformed, which Validate reports.
func (c *Config) portRange() (r PortRange, ok bool) {
	if c.Network.Mode != ModePort {
		return PortRange{}, false
	}
	r, err := ParsePortRange(c.Network.Port.ONVIFPorts)
	return r, err == nil
}

// ExpandSpec returns one spec per camera name that spec expands to (see
// ExpandNames and NextNames): the name set, no count, and a fixed ONVIF port
// numbered consecutively from spec.ONVIFPort. Everything else is copied as
// written. In port mode, all fixed ports must be in network.port.onvif_ports.
func (c *Config) ExpandSpec(spec CameraSpec, names []string) ([]CameraSpec, error) {
	if err := c.checkFixedPorts(spec.ONVIFPort, len(names)); err != nil {
		return nil, fmt.Errorf("camera %q: %w", spec.Name, err)
	}
	out := make([]CameraSpec, 0, len(names))
	for i, name := range names {
		s := spec
		s.Name = name
		s.Count = nil
		if spec.ONVIFPort != nil {
			p := *spec.ONVIFPort + i
			s.ONVIFPort = &p
		}
		out = append(out, s)
	}
	return out, nil
}

// checkFixedPorts checks that count ports starting at first are in
// network.port.onvif_ports. Outside port mode fixed ports are ignored.
func (c *Config) checkFixedPorts(first *int, count int) error {
	r, ok := c.portRange()
	if !ok || first == nil {
		return nil
	}
	p := *first
	switch {
	case !r.Contains(p):
		return fmt.Errorf("onvif_port %d is outside network.port.onvif_ports %s: use a port of the range or widen it", p, r)
	case count > r.Last-p+1:
		return fmt.Errorf("onvif_port %d with count %d needs ports %d-%d, but network.port.onvif_ports is %s: "+
			"use a lower onvif_port or count, or widen the range", p, count, p, p+count-1, r)
	}
	return nil
}

// checkDuplicatePorts reports ONVIF ports used by more than one camera. With
// count, whole blocks of ports can overlap, so only the first one is named.
func checkDuplicatePorts(cams []ResolvedCamera) error {
	var (
		users = make(map[int]string)
		first error
		more  int
	)
	for _, cam := range cams {
		p := cam.ONVIFPort
		if p == 0 {
			continue
		}
		other, dup := users[p]
		switch {
		case !dup:
			users[p] = cam.Name
		case first == nil:
			first = fmt.Errorf("%w: %d is used by both %q and %q", ErrDuplicatePort, p, other, cam.Name)
		default:
			more++
		}
	}
	if more > 0 {
		first = fmt.Errorf("%w (and %d more)", first, more)
	}
	if first != nil {
		first = fmt.Errorf("%w: give them different onvif_port values", first)
	}
	return first
}

// AssignONVIFPorts gives every camera of cams without an ONVIF port the
// lowest free port of network.port.onvif_ports, in order. Ports already set
// (fixed ports, and those of running cameras in a run-time "add") are never
// handed out, wherever they are in cams, so the result only depends on cams.
// It fails with ErrNoFreePort, changing nothing, when the range is too small.
// Outside port mode it does nothing.
func (c *Config) AssignONVIFPorts(cams []ResolvedCamera) error {
	r, ok := c.portRange()
	if !ok {
		return nil
	}
	used := make(map[int]bool)
	need := 0
	for _, cam := range cams {
		if cam.ONVIFPort == 0 {
			need++
		} else {
			used[cam.ONVIFPort] = true
		}
	}
	if free := r.Len() - len(used); need > free {
		return fmt.Errorf("%w: network.port.onvif_ports %s has %d port(s), %d of them taken, but %d more camera(s) need one: "+
			"widen the range by at least %d port(s) or use fewer cameras", ErrNoFreePort, r, r.Len(), len(used), need, need-free)
	}
	next := r.First
	for i := range cams {
		if cams[i].ONVIFPort != 0 {
			continue
		}
		for used[next] {
			next++
		}
		cams[i].ONVIFPort = next
		next++
	}
	return nil
}
