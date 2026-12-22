package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/takiren/network-camsim/internal/camera"
)

// portLikeStrategy attaches cameras like port mode, without listening. A port
// in busy fails as if another program used it.
type portLikeStrategy struct{ busy map[int]bool }

func (s *portLikeStrategy) Attach(cam *camera.Camera) (camera.Attachment, error) {
	p := cam.Config().ONVIFPort
	if s.busy[p] {
		return nil, fmt.Errorf("camera %q: port %d: %w", cam.Name(), p, errors.New("in use"))
	}
	return staticAttachment(camera.Endpoint{RTSPPort: 8554, RTSPPath: "/" + cam.Name() + "/stream1",
		HTTPPort: p, ONVIFPath: "/onvif", SnapshotPath: "/snapshot.jpg"}), nil
}

func (s *portLikeStrategy) Close() {}

const portConfig = `version: 1
network: {mode: port, port: {onvif_ports: 18001-18008}}
sources: {default: {file: FIXTURE, fps: 15}}
defaults: {source: default}
cameras:
  - {name: gate, count: 2}
  - {name: lobby, count: 2, onvif_port: 18004}
`

// onvifPorts returns "name:port" for each camera, from its ONVIF URL.
func onvifPorts(t *testing.T, cams []Camera) []string {
	t.Helper()
	out := make([]string, 0, len(cams))
	for _, c := range cams {
		hostPort, ok := strings.CutSuffix(strings.TrimPrefix(c.ONVIFURL, "http://cams.example:"), "/onvif/device_service")
		if !ok || c.SnapshotURL != "http://cams.example:"+hostPort+"/snapshot.jpg" {
			t.Errorf("%s: onvif %q, snapshot %q", c.Name, c.ONVIFURL, c.SnapshotURL)
		}
		out = append(out, c.Name+":"+hostPort)
	}
	return out
}

func TestPortMode(t *testing.T) {
	st := &portLikeStrategy{busy: map[int]bool{}}
	srv, _, _ := newTestServerFrom(t, portConfig, st)
	list := func(want ...string) {
		t.Helper()
		l := decode[CameraList](t, do(t, srv, "GET", "/api/v1/cameras", ""), http.StatusOK)
		if got := onvifPorts(t, l.Cameras); !slices.Equal(got, want) {
			t.Errorf("cameras = %v, want %v", got, want)
		}
	}
	list("gate-01:18001", "gate-02:18002", "lobby-01:18004", "lobby-02:18005")

	fail := func(body string, code int, want string) {
		t.Helper()
		e := decode[Error](t, do(t, srv, "POST", "/api/v1/cameras", body), code)
		if !strings.Contains(e.Error, want) {
			t.Errorf("POST %s: error %q, want %q", body, e.Error, want)
		}
	}
	fail(`[{"name": "x", "onvif_port": 18001}]`, http.StatusConflict, `18001 is used by both "gate-01" and "x"`)
	fail(`[{"name": "x", "count": 5}]`, http.StatusConflict, "not enough ONVIF ports")
	fail(`[{"name": "x", "onvif_port": 17000}]`, http.StatusBadRequest, "outside network.port.onvif_ports")
	fail(`[{"name": "x", "count": 2, "onvif_port": 18008}]`, http.StatusBadRequest, "needs ports 18008-18009")
	// A later camera of the request fails: the first ones are removed again.
	st.busy[18006] = true
	fail(`[{"name": "x", "count": 2}]`, http.StatusInternalServerError, `camera "x-02": port 18006`)
	delete(st.busy, 18006)
	list("gate-01:18001", "gate-02:18002", "lobby-01:18004", "lobby-02:18005")

	// Fixed ports win over automatic ones listed before them.
	l := decode[CameraList](t, do(t, srv, "POST", "/api/v1/cameras",
		`[{"name": "auto", "count": 2}, {"name": "fix", "onvif_port": 18003}]`), http.StatusCreated)
	if got, want := onvifPorts(t, l.Cameras), []string{"auto-01:18006", "auto-02:18007", "fix:18003"}; !slices.Equal(got, want) {
		t.Errorf("added %v, want %v", got, want)
	}

	// Removing cameras gives their ports back.
	do(t, srv, "DELETE", "/api/v1/cameras?match=lobby-*", "")
	do(t, srv, "DELETE", "/api/v1/cameras/gate-01", "")
	l = decode[CameraList](t, do(t, srv, "POST", "/api/v1/cameras", `[{"name": "n", "count": 3}]`), http.StatusCreated)
	if got, want := onvifPorts(t, l.Cameras), []string{"n-01:18001", "n-02:18004", "n-03:18005"}; !slices.Equal(got, want) {
		t.Errorf("added %v, want %v", got, want)
	}

	// Only the fixed port is exported.
	r := do(t, srv, "GET", "/api/v1/config", "")
	if n := strings.Count(string(r.body), "onvif_port: 18"); n != 1 || !strings.Contains(string(r.body), "onvif_port: 18003") {
		t.Errorf("exported:\n%s", r.body)
	}
}
