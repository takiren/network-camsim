package camera

import (
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"

	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/rtsp"
)

// Strategy exposes cameras on the network (design 4.1). Attach and Detach
// are called by the [Manager], one at a time.
type Strategy interface {
	// Attach makes cam reachable (allocating whatever it needs, such as a
	// path, an address or a server) and returns a handle to undo it.
	//
	// Clients may reach the camera's RTSP and HTTP services before Attach
	// returns, that is while the camera is still StateStarting and before
	// Camera.Endpoint reports anything. Whatever those services consult on
	// the Camera (configuration, source, snapshot, fault state) must therefore be set up before Attach is called, and
	// Strategies must build the endpoint from their own data rather than
	// from Camera.Endpoint.
	Attach(cam *Camera) (Attachment, error)
	// Close releases the resources shared by all cameras. The Manager calls
	// it after every camera has been detached.
	Close()
}

// Attachment is a camera exposed by a [Strategy].
type Attachment interface {
	// Endpoint returns where the camera is reached.
	Endpoint() Endpoint
	// Sessions returns the number of RTSP sessions of the camera.
	Sessions() int
	// DropSessions closes the RTSP sessions of the camera without TEARDOWN.
	// The camera keeps accepting new ones.
	DropSessions()
	// Detach stops serving the camera and closes all of its sessions. When
	// it returns, nothing uses the camera's media source anymore.
	Detach()
}

// Endpoint is where a camera is reached.
type Endpoint struct {
	// Host is the host clients use. Empty means it depends on how the
	// client reached the daemon (path and port mode without advertise_host; design
	// 4.3): use the request's Host, see RTSPURL.
	Host string
	// RTSPPort is the RTSP port.
	RTSPPort int
	// RTSPPath is the stream path, e.g. "/entrance/stream1".
	RTSPPath string

	// HTTPPort is the port of the ONVIF/HTTP server, 0 when the camera has
	// no ONVIF services.
	HTTPPort int
	// ONVIFPath is the path prefix of the ONVIF services, e.g.
	// "/onvif/entrance" (path mode) or "/onvif" (ip and port mode). The services are
	// at ONVIFPath+"/device_service" and ONVIFPath+"/media_service".
	ONVIFPath string
	// SnapshotPath is the path of the JPEG snapshot, e.g.
	// "/entrance/snapshot.jpg", or "" when the camera has none.
	SnapshotPath string
}

// RTSPURL returns the RTSP URL of the camera. fallbackHost is used when
// e.Host is empty (e.g. the host part of an HTTP request's Host header).
// The default RTSP port 554 is omitted ("rtsp://172.30.1.5/stream1").
func (e Endpoint) RTSPURL(fallbackHost string) string {
	host := e.Host
	if host == "" {
		host = fallbackHost
	}
	if e.RTSPPort == defaultRTSPPort {
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		return "rtsp://" + host + e.RTSPPath
	}
	return "rtsp://" + net.JoinHostPort(host, strconv.Itoa(e.RTSPPort)) + e.RTSPPath
}

// defaultRTSPPort is the well-known RTSP port, left out of URLs.
const defaultRTSPPort = 554

// PathOptions configures a [PathStrategy].
type PathOptions struct {
	// Address is the host:port of the shared RTSP server.
	Address string
	// UDPRTPAddress is the host:port of the server RTP port for UDP (RTCP
	// uses +1). Empty disables UDP.
	UDPRTPAddress string
	// DisableTCP rejects the TCP transport.
	DisableTCP bool
	// HTTPAddress is the host:port of the shared ONVIF/HTTP server. Empty
	// disables ONVIF and snapshots.
	HTTPAddress string
	// HTTP configures the ONVIF services.
	HTTP HTTPOptions
	// AdvertiseHost is the host put in endpoints. Empty leaves
	// Endpoint.Host empty.
	AdvertiseHost string
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// PathOptionsFromConfig derives the path-mode options from the
// configuration: the RTSP server listens on network.path.listen_host:
// network.path.rtsp_port, and UDP uses rtsp.udp_rtp_port (and +1) on the same
// host when "udp" is among rtsp.transports. ONVIF and snapshots are served on
// network.path.listen_host:network.path.onvif_port. When "tcp" is not listed, TCP
// SETUPs get 461; see rtsp.Config.DisableTCP for the limitation with clients
// that offer TCP and UDP together.
func PathOptionsFromConfig(cfg *config.Config) PathOptions {
	p := cfg.Network.Path
	o := PathOptions{
		Address:       net.JoinHostPort(p.ListenHost, strconv.Itoa(p.RTSPPort)),
		AdvertiseHost: p.AdvertiseHost,
		DisableTCP:    true,
		HTTPAddress:   net.JoinHostPort(p.ListenHost, strconv.Itoa(p.ONVIFPort)),
		HTTP:          httpOptionsFromTolerance(cfg.ONVIF.AuthTimeTolerance),
	}
	for _, t := range cfg.RTSP.Transports {
		switch t {
		case config.TransportTCP:
			o.DisableTCP = false
		case config.TransportUDP:
			o.UDPRTPAddress = net.JoinHostPort(p.ListenHost, strconv.Itoa(cfg.RTSP.UDPRTPPort))
		}
	}
	return o
}

// PathStrategy implements path mode: one RTSP server and one HTTP server
// shared by all cameras. Each camera is mounted at "/<name>/stream1" on the
// RTSP server, and serves ONVIF at "/onvif/<name>/device_service" and
// "/onvif/<name>/media_service" and its snapshot at "/<name>/snapshot.jpg" on
// the HTTP server.
type PathStrategy struct {
	srv       *rtsp.Server
	host      string
	port      int
	streamDir string

	http     *sharedHTTP // nil when HTTP is disabled
	httpOpts HTTPOptions
}

// NewPathStrategy starts the shared RTSP server and, when o.HTTPAddress is
// set, the shared HTTP server.
func NewPathStrategy(o PathOptions) (*PathStrategy, error) {
	srv, err := rtsp.NewServer(rtsp.Config{
		Address:       o.Address,
		UDPRTPAddress: o.UDPRTPAddress,
		DisableTCP:    o.DisableTCP,
		Logger:        o.Logger,
	})
	if err != nil {
		return nil, err
	}
	port := 0
	if a, ok := srv.Addr().(*net.TCPAddr); ok {
		port = a.Port
	}
	p := &PathStrategy{srv: srv, host: o.AdvertiseHost, port: port, streamDir: "stream1", httpOpts: o.HTTP}
	if o.HTTPAddress != "" {
		p.http, err = startSharedHTTP(o.HTTPAddress, o.Logger)
		if err != nil {
			srv.Close()
			return nil, err
		}
	}
	return p, nil
}

// Addr returns the address of the shared RTSP listener.
func (p *PathStrategy) Addr() net.Addr { return p.srv.Addr() }

// HTTPAddr returns the address of the shared HTTP listener, or nil when HTTP
// is disabled.
func (p *PathStrategy) HTTPAddr() net.Addr {
	if p.http == nil {
		return nil
	}
	return p.http.addr()
}

// Attach implements Strategy.
func (p *PathStrategy) Attach(cam *Camera) (Attachment, error) {
	path := "/" + cam.Name() + "/" + p.streamDir
	err := p.srv.AddMount(rtsp.Mount{
		Path:           path,
		Label:          cam.Name(),
		Auth:           cam.Config().Auth,
		Source:         cam.Source(),
		NewSessionHook: cam.NewSessionHook,
		Intercept:      cam.InterceptRTSP,
	})
	if err != nil {
		return nil, fmt.Errorf("camera %q: %w", cam.Name(), err)
	}
	a := &pathAttachment{
		srv:  p.srv,
		name: cam.Name(),
		ep:   Endpoint{Host: p.host, RTSPPort: p.port, RTSPPath: path},
	}
	if p.http != nil {
		a.http = p.http
		a.ep.HTTPPort = p.http.port()
		a.ep.ONVIFPath = "/onvif/" + cam.Name()
		if cam.Snapshot() != nil {
			a.ep.SnapshotPath = "/" + cam.Name() + "/snapshot.jpg"
		}
		p.http.router.add(cam.Name(), newHTTPHandler(cam, a.ep, p.httpOpts))
	}
	return a, nil
}

// Close implements Strategy. It stops the shared servers.
func (p *PathStrategy) Close() {
	if p.http != nil {
		p.http.close()
	}
	p.srv.Close()
}

type pathAttachment struct {
	srv  *rtsp.Server
	http *sharedHTTP // nil when HTTP is disabled
	name string
	ep   Endpoint
}

func (a *pathAttachment) Endpoint() Endpoint { return a.ep }
func (a *pathAttachment) Sessions() int      { return a.srv.Sessions(a.ep.RTSPPath) }
func (a *pathAttachment) DropSessions()      { a.srv.DropSessions(a.ep.RTSPPath) }

func (a *pathAttachment) Detach() {
	if a.http != nil {
		a.http.router.remove(a.name)
	}
	a.srv.RemoveMount(a.ep.RTSPPath)
}
