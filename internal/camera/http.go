package camera

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/takiren/network-camsim/internal/onvif"
)

// Paths of the ONVIF services below Endpoint.ONVIFPath. The ONVIF handler
// relies on the "media_service" suffix to resolve requests whose action has
// no namespace.
const (
	deviceServicePath = "/device_service"
	mediaServicePath  = "/media_service"
)

// maxSnapshotSize bounds the snapshot file, which is kept in memory.
const maxSnapshotSize = 16 << 20

// HTTPOptions configures the ONVIF/HTTP services of the cameras. It does not
// depend on the network mode: every Strategy serves the same per-camera
// handler (see newHTTPHandler), only at different addresses and paths.
type HTTPOptions struct {
	// AuthTimeTolerance is the accepted skew of WS-Security Created
	// timestamps. Zero means onvif.DefaultTimeTolerance.
	AuthTimeTolerance time.Duration
}

// httpOptionsFromTolerance converts onvif.auth_time_tolerance, where 0
// means "no skew accepted", to HTTPOptions, where 0 means the default.
func httpOptionsFromTolerance(d time.Duration) HTTPOptions {
	if d <= 0 {
		d = time.Nanosecond
	}
	return HTTPOptions{AuthTimeTolerance: d}
}

// loadSnapshot reads a JPEG snapshot. An empty path yields nil without
// error, and so does a missing file unless required is set.
func loadSnapshot(path string, required bool) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	fi, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) && !required:
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("snapshot: %w", err)
	case !fi.Mode().IsRegular():
		return nil, fmt.Errorf("snapshot %s: not a regular file", path)
	case fi.Size() > maxSnapshotSize:
		return nil, fmt.Errorf("snapshot %s: larger than %d bytes", path, maxSnapshotSize)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	// JPEG files start with an SOI marker followed by another marker.
	if len(data) < 3 || data[0] != 0xFF || data[1] != 0xD8 || data[2] != 0xFF {
		return nil, fmt.Errorf("snapshot %s: not a JPEG file", path)
	}
	return data, nil
}

// newHTTPHandler returns the ONVIF Device and Media services and the JPEG
// snapshot of cam, served at the paths of ep:
//
//	ep.ONVIFPath + "/device_service"
//	ep.ONVIFPath + "/media_service"
//	ep.SnapshotPath (when not empty)
//
// Every other path gets 404. The URLs advertised in ONVIF responses are
// built from ep (see Endpoint.HTTPURL and Endpoint.RTSPURL). Authentication
// uses the camera's resolved credentials, the same as RTSP. The camera's
// faults are applied to every request.
func newHTTPHandler(cam *Camera, ep Endpoint, o HTTPOptions) http.Handler {
	info := cam.Source().Info()
	dev := &onvifDevice{
		cam: cam,
		ep:  ep,
		video: onvif.VideoInfo{
			Encoding:    string(info.Codec),
			Width:       info.Width,
			Height:      info.Height,
			FPS:         float64(cam.Source().FPS()),
			GOPLength:   info.GOPSize,
			H264Profile: info.ProfileName(),
		},
	}
	oh := onvif.NewHandler(dev, onvif.Options{TimeTolerance: o.AuthTimeTolerance, Hooks: cam.onvifHooks()})
	mux := http.NewServeMux()
	mux.Handle(ep.ONVIFPath+deviceServicePath, oh)
	mux.Handle(ep.ONVIFPath+mediaServicePath, oh)
	if cam.Snapshot() != nil && ep.SnapshotPath != "" {
		mux.Handle(ep.SnapshotPath, oh.Protect(snapshotHandler(cam.Snapshot)))
	}
	return cam.offlineHTTP(mux)
}

// snapshotHandler serves a JPEG to GET and HEAD, calling get on every request
// so dynamic sources (such as image directories) always return the current
// picture.
func snapshotHandler(get func() []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		jpeg := get()
		if jpeg == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		// A real camera returns a new picture every time.
		w.Header().Set("Cache-Control", "no-store")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(jpeg))
	})
}

// onvifDevice implements onvif.Device for a camera.
type onvifDevice struct {
	cam   *Camera
	ep    Endpoint
	video onvif.VideoInfo
}

func (d *onvifDevice) Info() onvif.DeviceInfo {
	cfg := d.cam.Config()
	return onvif.DeviceInfo{
		Name:            cfg.Name,
		Manufacturer:    cfg.Device.Manufacturer,
		Model:           cfg.Device.Model,
		FirmwareVersion: cfg.Device.Firmware,
		SerialNumber:    cfg.Device.Serial,
		HardwareID:      cfg.Device.HardwareID,
	}
}

func (d *onvifDevice) Credentials() (onvif.Credentials, bool) {
	a := d.cam.Config().Auth
	return onvif.Credentials{Username: a.User, Password: a.Password}, a.Enabled
}

func (d *onvifDevice) Video() onvif.VideoInfo { return d.video }

func (d *onvifDevice) ServiceURL(host string, svc onvif.Service) string {
	p := deviceServicePath
	if svc == onvif.ServiceMedia {
		p = mediaServicePath
	}
	return d.ep.HTTPURL(host, d.ep.ONVIFPath+p)
}

func (d *onvifDevice) StreamURI(host string) string { return d.ep.RTSPURL(hostOnly(host)) }

func (d *onvifDevice) SnapshotURI(host string) string {
	if d.ep.SnapshotPath == "" || d.cam.Snapshot() == nil {
		return ""
	}
	return d.ep.HTTPURL(host, d.ep.SnapshotPath)
}

func (d *onvifDevice) Now() time.Time { return time.Now() }

// HTTPURL returns the URL of path on the camera's HTTP server.
//
// When e.Host is set, the URL is http://<e.Host>:<e.HTTPPort><path>, the
// port being left out when it is 80. Otherwise (path or port mode without
// advertise_host; design 4.3) requestHost, the HTTP Host the client used,
// is taken as is, port included: the client demonstrably reached the
// server there, which keeps the URL usable through port mappings.
func (e Endpoint) HTTPURL(requestHost, path string) string {
	if e.Host == "" {
		return "http://" + requestHost + path
	}
	if e.HTTPPort == 80 || e.HTTPPort == 0 {
		host := e.Host
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		return "http://" + host + path
	}
	return "http://" + net.JoinHostPort(e.Host, strconv.Itoa(e.HTTPPort)) + path
}

// hostOnly returns the host part of an HTTP Host value ("host", "host:port",
// "[v6]" or "[v6]:port").
func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
}
