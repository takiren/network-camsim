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
	// Detach stops serving the camera and closes all of its sessions. When
	// it returns, nothing uses the camera's media source anymore.
	Detach()
}

// Endpoint is where a camera is reached.
type Endpoint struct {
	// Host is the host clients use. Empty means it depends on how the
	// client reached the daemon (path mode without advertise_host; design
	// 4.3): use the request's Host, see RTSPURL.
	Host string
	// RTSPPort is the RTSP port.
	RTSPPort int
	// RTSPPath is the stream path, e.g. "/entrance/stream1".
	RTSPPath string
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
	// AdvertiseHost is the host put in endpoints. Empty leaves
	// Endpoint.Host empty.
	AdvertiseHost string
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// PathOptionsFromConfig derives the path-mode options from the
// configuration: the RTSP server listens on network.path.listen_host:
// network.path.rtsp_port, and UDP uses rtsp.udp_rtp_port (and +1) on the same
// host when "udp" is among rtsp.transports. When "tcp" is not listed, TCP
// SETUPs get 461; see rtsp.Config.DisableTCP for the limitation with clients
// that offer TCP and UDP together.
func PathOptionsFromConfig(cfg *config.Config) PathOptions {
	p := cfg.Network.Path
	o := PathOptions{
		Address:       net.JoinHostPort(p.ListenHost, strconv.Itoa(p.RTSPPort)),
		AdvertiseHost: p.AdvertiseHost,
		DisableTCP:    true,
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

// PathStrategy implements path mode: one RTSP server shared by all cameras,
// each mounted at "/<name>/stream1".
type PathStrategy struct {
	srv       *rtsp.Server
	host      string
	port      int
	streamDir string
}

// NewPathStrategy starts the shared RTSP server.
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
	return &PathStrategy{srv: srv, host: o.AdvertiseHost, port: port, streamDir: "stream1"}, nil
}

// Addr returns the address of the shared RTSP listener.
func (p *PathStrategy) Addr() net.Addr { return p.srv.Addr() }

// Attach implements Strategy.
func (p *PathStrategy) Attach(cam *Camera) (Attachment, error) {
	path := "/" + cam.Name() + "/" + p.streamDir
	err := p.srv.AddMount(rtsp.Mount{
		Path:           path,
		Label:          cam.Name(),
		Auth:           cam.Config().Auth,
		Source:         cam.Source(),
		NewSessionHook: cam.NewSessionHook,
	})
	if err != nil {
		return nil, fmt.Errorf("camera %q: %w", cam.Name(), err)
	}
	return &pathAttachment{
		srv: p.srv,
		ep:  Endpoint{Host: p.host, RTSPPort: p.port, RTSPPath: path},
	}, nil
}

// Close implements Strategy. It stops the shared RTSP server.
func (p *PathStrategy) Close() { p.srv.Close() }

type pathAttachment struct {
	srv *rtsp.Server
	ep  Endpoint
}

func (a *pathAttachment) Endpoint() Endpoint { return a.ep }
func (a *pathAttachment) Sessions() int      { return a.srv.Sessions(a.ep.RTSPPath) }
func (a *pathAttachment) Detach()            { a.srv.RemoveMount(a.ep.RTSPPath) }
