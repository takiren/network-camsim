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
// that stops the server. On Detach, stop is called first: before the RTSP
// server is closed and the alias is removed.
//
// IPService runs while the camera is still being attached, so cam.Endpoint()
// is the zero Endpoint at that point. Build addresses and URLs from addr
// (and the configured ports), or read cam.Endpoint() per request, once the
// camera is running.
type IPService func(cam *Camera, addr netip.Addr) (stop func(), err error)

// ipStreamPath is the RTSP path of a camera in ip mode.
const ipStreamPath = "/stream1"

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
	// earlier. A camera with one of these IPs claims the reservation, and
	// gives it back (rather than to the pool) when it is removed, so the
	// address stays set aside for it until the strategy is closed.
	Reserved []netip.Addr
	// RTSPPort is the RTSP (TCP) port of every camera (rtsp.port). 0 picks
	// a free port per camera (tests).
	RTSPPort int
	// UDPRTPPort is the server RTP port of every camera for UDP (RTCP
	// uses +1). 0 disables UDP.
	UDPRTPPort int
	// DisableTCP rejects the TCP transport (see rtsp.Config.DisableTCP).
	DisableTCP bool
	// HTTP, when not nil, gives every camera its own ONVIF/HTTP server at
	// <ip>:HTTP.Port with the ONVIF services at "/onvif/device_service" and
	// "/onvif/media_service" and the snapshot at "/snapshot.jpg". It is
	// started as an IPService, before Services. It needs a fixed RTSPPort,
	// which ONVIF advertises in stream URIs.
	HTTP *IPHTTPOptions
	// Services are additional per-camera servers, started in order.
	Services []IPService
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// IPHTTPOptions configures the per-camera ONVIF/HTTP servers of ip mode.
type IPHTTPOptions struct {
	// Port is the HTTP port of every camera (onvif.port). Required.
	Port int
	HTTPOptions
}

// IPOptionsFromConfig derives the ip-mode options from the configuration:
// rtsp.port, rtsp.udp_rtp_port (when "udp" is among rtsp.transports),
// network.ip.prefix_len, the fixed IPs of cams, and ONVIF/HTTP on
// onvif.port with onvif.auth_time_tolerance. Pool, Aliases and Logger are
// left for the caller.
func IPOptionsFromConfig(cfg *config.Config, cams []config.ResolvedCamera) IPOptions {
	o := IPOptions{
		PrefixLen:  cfg.Network.IP.PrefixLen,
		RTSPPort:   cfg.RTSP.Port,
		DisableTCP: true,
		HTTP: &IPHTTPOptions{
			Port:        cfg.ONVIF.Port,
			HTTPOptions: httpOptionsFromTolerance(cfg.ONVIF.AuthTimeTolerance),
		},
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
// RTSP server bound to that address with the stream at "/stream1". With
// IPOptions.HTTP, it also gets its own ONVIF/HTTP server on that address
// ("/onvif/device_service", "/onvif/media_service", "/snapshot.jpg").
type IPStrategy struct {
	o   IPOptions
	log *slog.Logger

	fixed map[netip.Addr]struct{} // o.Reserved; read-only after NewIPStrategy

	mu       sync.Mutex
	reserved map[netip.Addr]struct{} // fixed IPs reserved in the pool, not claimed
	closed   bool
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
	if o.HTTP != nil && (o.RTSPPort == 0 || o.HTTP.Port == 0) {
		// ONVIF advertises both ports, so they must be known up front.
		return nil, errors.New("camera: ip mode with ONVIF needs fixed RTSP and HTTP ports")
	}
	s := &IPStrategy{
		o:        o,
		log:      o.Logger,
		fixed:    make(map[netip.Addr]struct{}),
		reserved: make(map[netip.Addr]struct{}),
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if o.HTTP != nil {
		s.o.Services = append([]IPService{s.httpService}, o.Services...)
	}
	for _, ip := range o.Reserved {
		if err := o.Pool.Reserve(ip); err != nil {
			s.releaseReserved()
			return nil, fmt.Errorf("camera: reserve fixed ip: %w", err)
		}
		s.reserved[ip] = struct{}{}
		s.fixed[ip] = struct{}{}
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
	a.ep = s.endpoint(cam, ip, port)
	err = srv.AddMount(rtsp.Mount{
		Path:           a.ep.RTSPPath,
		Label:          cam.Name(),
		Auth:           cam.Config().Auth,
		Source:         cam.Source(),
		NewSessionHook: cam.NewSessionHook,
		Intercept:      cam.InterceptRTSP,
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
func (s *IPStrategy) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.releaseReserved()
}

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

// release gives back the address of a detached camera: a fixed IP known in
// advance goes back to the reservations, any other address to the pool.
func (s *IPStrategy) release(ip netip.Addr) error {
	s.mu.Lock()
	if _, ok := s.fixed[ip]; ok && !s.closed {
		s.reserved[ip] = struct{}{} // still reserved in the pool
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	return s.o.Pool.Release(ip)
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

func (a *ipAttachment) DropSessions() { a.srv.DropSessions(a.ep.RTSPPath) }

// Detach stops the services and the RTSP server, removes the alias and
// gives the address back (see IPStrategy.release). It also undoes a partial Attach.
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
	if err := a.s.release(a.alias.Addr()); err != nil {
		a.s.log.Error("release camera ip", "camera", a.name, "ip", a.alias.Addr(), "error", err)
	}
}

// endpoint returns the endpoint of cam at ip, whose RTSP server listens on
// rtspPort. The HTTP part is filled in when IPOptions.HTTP is set.
func (s *IPStrategy) endpoint(cam *Camera, ip netip.Addr, rtspPort int) Endpoint {
	ep := Endpoint{Host: ip.String(), RTSPPort: rtspPort, RTSPPath: ipStreamPath}
	if s.o.HTTP != nil {
		ep.HTTPPort = s.o.HTTP.Port
		ep.ONVIFPath = "/onvif"
		if cam.Snapshot() != nil {
			ep.SnapshotPath = "/snapshot.jpg"
		}
	}
	return ep
}

// httpService is the IPService of IPOptions.HTTP: it serves newHTTPHandler
// on <addr>:HTTP.Port. The endpoint given to the handler is built from addr
// and the configured ports, since cam.Endpoint() is not set yet.
func (s *IPStrategy) httpService(cam *Camera, addr netip.Addr) (func(), error) {
	ep := s.endpoint(cam, addr, s.o.RTSPPort)
	srv, err := startHTTPServer(net.JoinHostPort(ep.Host, strconv.Itoa(ep.HTTPPort)),
		newHTTPHandler(cam, ep, s.o.HTTP.HTTPOptions), s.log.With("camera", cam.Name()))
	if err != nil {
		return nil, err
	}
	return srv.close, nil
}
