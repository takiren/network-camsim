package camera

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"syscall"

	"github.com/takiren/network-camsim/internal/config"
)

// PortOptions configures a [PortStrategy].
type PortOptions struct {
	// PathOptions configures the shared RTSP server, as in path mode.
	// HTTPAddress is ignored: there is no shared HTTP server.
	PathOptions
	// HTTPHost is the host every camera's ONVIF/HTTP server listens on.
	HTTPHost string
}

// PortOptionsFromConfig derives the port-mode options from the configuration:
// those of path mode (see PathOptionsFromConfig) without the shared HTTP
// server. The cameras' HTTP servers listen on network.path.listen_host.
func PortOptionsFromConfig(cfg *config.Config) PortOptions {
	o := PortOptions{PathOptions: PathOptionsFromConfig(cfg), HTTPHost: cfg.Network.Path.ListenHost}
	o.HTTPAddress = ""
	return o
}

// PortStrategy implements port mode, for clients that cannot handle ONVIF
// URLs with a camera name in the path. RTSP is served like in path mode, by
// one server at "/<name>/stream1". For ONVIF, every camera gets its own HTTP
// server on its own port (config.ResolvedCamera.ONVIFPort) with the paths of
// ip mode: "/onvif/device_service", "/onvif/media_service" and
// "/snapshot.jpg".
//
// The strategy does not pick ports: they are part of the resolved camera (see
// config.Config.AssignONVIFPorts).
type PortStrategy struct {
	path     *PathStrategy // without its HTTP server
	host     string
	httpOpts HTTPOptions
	log      *slog.Logger
}

// NewPortStrategy starts the shared RTSP server.
func NewPortStrategy(o PortOptions) (*PortStrategy, error) {
	o.HTTPAddress = ""
	path, err := NewPathStrategy(o.PathOptions)
	if err != nil {
		return nil, err
	}
	s := &PortStrategy{path: path, host: o.HTTPHost, httpOpts: o.HTTP, log: o.Logger}
	if s.log == nil {
		s.log = slog.Default()
	}
	return s, nil
}

// Attach implements Strategy: it mounts the camera on the shared RTSP server
// and starts its HTTP server. A port that is in use is an error; no other port
// is tried, so that a camera is never found at an unexpected one.
func (s *PortStrategy) Attach(cam *Camera) (Attachment, error) {
	port := cam.Config().ONVIFPort
	if port == 0 {
		return nil, fmt.Errorf("camera %q: no ONVIF port assigned", cam.Name())
	}
	att, err := s.path.Attach(cam)
	if err != nil {
		return nil, err
	}
	ep := att.Endpoint()
	ep.HTTPPort = port
	ep.ONVIFPath = "/onvif"
	if cam.Snapshot() != nil {
		ep.SnapshotPath = "/snapshot.jpg"
	}
	srv, err := startHTTPServer(net.JoinHostPort(s.host, strconv.Itoa(port)),
		newHTTPHandler(cam, ep, s.httpOpts), s.log.With("camera", cam.Name()))
	if err != nil {
		att.Detach()
		if errors.Is(err, syscall.EADDRINUSE) {
			return nil, fmt.Errorf("camera %q: ONVIF port %d is already in use by another program: "+
				"stop it, or change onvif_port or network.port.onvif_ports: %w", cam.Name(), port, err)
		}
		return nil, fmt.Errorf("camera %q: ONVIF port %d: %w", cam.Name(), port, err)
	}
	return &portAttachment{Attachment: att, http: srv, ep: ep}, nil
}

// Close implements Strategy. It stops the shared RTSP server.
func (s *PortStrategy) Close() { s.path.Close() }

// portAttachment is the path-mode attachment of the RTSP stream plus the
// camera's HTTP server.
type portAttachment struct {
	Attachment
	http *httpServer
	ep   Endpoint
}

func (a *portAttachment) Endpoint() Endpoint { return a.ep }

// Detach implements Attachment. The HTTP port is free when it returns.
func (a *portAttachment) Detach() {
	a.http.close()
	a.Attachment.Detach()
}
