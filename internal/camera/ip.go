package camera

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"sync"

	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/netif"
	"github.com/takiren/network-camsim/internal/rtsp"
)

// AliasManager adds and removes the IP aliases of cameras on the network
// interface. *netif.AliasManager implements it; tests use a fake.
type AliasManager interface {
	Add(addr netip.Prefix) error
	Remove(addr netip.Prefix) error
}

// IPService starts an additional per-camera server bound to the camera's
// address in ip mode, such as ONVIF/HTTP on onvif.port. It is called after
// the camera's alias is up and its RTSP server runs, and returns a function
// that stops the server (called on Detach, before the alias is removed).
type IPService func(cam *Camera, addr netip.Addr) (stop func(), err error)

// IPOptions configures an [IPStrategy].
type IPOptions struct {
	// Pool hands out camera addresses. Required.
	Pool *netif.Pool
	// Aliases puts camera addresses on the interface. Required.
	Aliases AliasManager
	// PrefixLen is the prefix length of each alias (network.ip.prefix_len).
	PrefixLen int
	// Reserved are fixed camera IPs known in advance (from the
	// configuration). They are reserved in the pool up front, so that
	// automatic allocation never hands them to another camera added
	// earlier. A camera with one of these IPs claims the reservation.
	Reserved []netip.Addr
	// RTSPPort is the RTSP (TCP) port of every camera (rtsp.port). 0 picks
	// a free port per camera (tests).
	RTSPPort int
	// UDPRTPPort is the server RTP port of every camera for UDP (RTCP
	// uses +1). 0 disables UDP.
	UDPRTPPort int
	// DisableTCP rejects the TCP transport (see rtsp.Config.DisableTCP).
	DisableTCP bool
	// Services are additional per-camera servers, started in order.
	Services []IPService
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// IPOptionsFromConfig derives the RTSP part of the ip-mode options from the
// configuration: rtsp.port, rtsp.udp_rtp_port (when "udp" is among
// rtsp.transports), network.ip.prefix_len and the fixed IPs of cams. Pool,
// Aliases and Logger are left for the caller.
func IPOptionsFromConfig(cfg *config.Config, cams []config.ResolvedCamera) IPOptions {
	o := IPOptions{
		PrefixLen:  cfg.Network.IP.PrefixLen,
		RTSPPort:   cfg.RTSP.Port,
		DisableTCP: true,
	}
	for _, t := range cfg.RTSP.Transports {
		switch t {
		case config.TransportTCP:
			o.DisableTCP = false
		case config.TransportUDP:
			o.UDPRTPPort = cfg.RTSP.UDPRTPPort
		}
	}
	for _, c := range cams {
		if c.IP.IsValid() {
			o.Reserved = append(o.Reserved, c.IP)
		}
	}
	return o
}

// IPStrategy implements ip mode (design 4.2): every camera gets its own
// address from the pool, added as an IP alias on the interface, and its own
// RTSP server bound to that address with the stream at "/stream1".
type IPStrategy struct {
	o   IPOptions
	log *slog.Logger

	mu       sync.Mutex
	reserved map[netip.Addr]struct{} // pre-reserved, not yet claimed
}

// NewIPStrategy returns an ip-mode strategy. Fixed IPs in o.Reserved are
// reserved in the pool right away.
func NewIPStrategy(o IPOptions) (*IPStrategy, error) {
	if o.Pool == nil || o.Aliases == nil {
		return nil, errors.New("camera: ip mode needs a pool and an alias manager")
	}
	if b := o.Pool.Prefix().Addr().BitLen(); o.PrefixLen < 1 || o.PrefixLen > b {
		return nil, fmt.Errorf("camera: invalid alias prefix length %d", o.PrefixLen)
	}
	s := &IPStrategy{o: o, log: o.Logger, reserved: make(map[netip.Addr]struct{})}
	if s.log == nil {
		s.log = slog.Default()
	}
	for _, ip := range o.Reserved {
		if err := o.Pool.Reserve(ip); err != nil {
			s.releaseReserved()
			return nil, fmt.Errorf("camera: reserve fixed ip: %w", err)
		}
		s.reserved[ip] = struct{}{}
	}
	return s, nil
}

// Attach implements Strategy: it takes the camera's fixed IP (or the lowest
// free address of the pool), adds the alias, starts the camera's RTSP
// server and the extra services. On failure, everything done so far is
// undone.
func (s *IPStrategy) Attach(cam *Camera) (_ Attachment, err error) {
	ip, err := s.acquire(cam.Config().IP)
	if err != nil {
		return nil, fmt.Errorf("camera %q: %w", cam.Name(), err)
	}
	a := &ipAttachment{s: s, name: cam.Name(), alias: netip.PrefixFrom(ip, s.o.PrefixLen)}
	defer func() {
		if err != nil {
			a.Detach()
		}
	}()

	if err := s.o.Aliases.Add(a.alias); err != nil {
		return nil, fmt.Errorf("camera %q: %w", cam.Name(), err)
	}
	a.aliasUp = true

	host := ip.String()
	rc := rtsp.Config{
		Address:    net.JoinHostPort(host, strconv.Itoa(s.o.RTSPPort)),
		DisableTCP: s.o.DisableTCP,
		Logger:     s.log.With("camera", cam.Name()),
	}
	if s.o.UDPRTPPort != 0 {
		rc.UDPRTPAddress = net.JoinHostPort(host, strconv.Itoa(s.o.UDPRTPPort))
	}
	srv, err := rtsp.NewServer(rc)
	if err != nil {
		return nil, fmt.Errorf("camera %q: %w", cam.Name(), err)
	}
	a.srv = srv
	port := s.o.RTSPPort
	if t, ok := srv.Addr().(*net.TCPAddr); ok {
		port = t.Port
	}
	a.ep = Endpoint{Host: host, RTSPPort: port, RTSPPath: "/stream1"}
	err = srv.AddMount(rtsp.Mount{
		Path:           a.ep.RTSPPath,
		Label:          cam.Name(),
		Auth:           cam.Config().Auth,
		Source:         cam.Source(),
		NewSessionHook: cam.NewSessionHook,
	})
	if err != nil {
		return nil, fmt.Errorf("camera %q: %w", cam.Name(), err)
	}

	for _, svc := range s.o.Services {
		stop, err := svc(cam, ip)
		if err != nil {
			return nil, fmt.Errorf("camera %q: %w", cam.Name(), err)
		}
		a.stops = append(a.stops, stop)
	}
	return a, nil
}

// Close implements Strategy. It returns the unclaimed fixed IPs to the pool.
func (s *IPStrategy) Close() { s.releaseReserved() }

// acquire returns the camera's address: fixed (claiming a pre-reservation
// or reserving it now) or the lowest free one.
func (s *IPStrategy) acquire(fixed netip.Addr) (netip.Addr, error) {
	if !fixed.IsValid() {
		return s.o.Pool.Allocate()
	}
	s.mu.Lock()
	_, pre := s.reserved[fixed]
	delete(s.reserved, fixed)
	s.mu.Unlock()
	if pre {
		return fixed, nil
	}
	if err := s.o.Pool.Reserve(fixed); err != nil {
		return netip.Addr{}, err
	}
	return fixed, nil
}

func (s *IPStrategy) releaseReserved() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ip := range s.reserved {
		_ = s.o.Pool.Release(ip) // reserved by NewIPStrategy, cannot fail
		delete(s.reserved, ip)
	}
}

type ipAttachment struct {
	s       *IPStrategy
	name    string
	alias   netip.Prefix
	aliasUp bool
	srv     *rtsp.Server
	stops   []func()
	ep      Endpoint
}

// The fields of ipAttachment are set by Attach before it returns and only
// read afterwards, except aliasUp and stops, which only Detach touches.

func (a *ipAttachment) Endpoint() Endpoint { return a.ep }

func (a *ipAttachment) Sessions() int {
	if a.srv == nil {
		return 0
	}
	return a.srv.Sessions(a.ep.RTSPPath)
}

// Detach stops the services and the RTSP server, removes the alias and
// returns the address to the pool. It also undoes a partial Attach.
func (a *ipAttachment) Detach() {
	for i := len(a.stops) - 1; i >= 0; i-- {
		a.stops[i]()
	}
	a.stops = nil
	if a.srv != nil {
		a.srv.Close() // idempotent; Sessions reports 0 afterwards
	}
	if a.aliasUp {
		if err := a.s.o.Aliases.Remove(a.alias); err != nil {
			// The address stays on the interface; a later Add of the same
			// alias is idempotent, so the pool can still hand it out.
			a.s.log.Error("remove camera ip alias", "camera", a.name, "alias", a.alias, "error", err)
		}
		a.aliasUp = false
	}
	if err := a.s.o.Pool.Release(a.alias.Addr()); err != nil {
		a.s.log.Error("release camera ip", "camera", a.name, "ip", a.alias.Addr(), "error", err)
	}
}
