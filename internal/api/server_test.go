package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/takiren/network-camsim/internal/camera"
	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/fault"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

const baseConfig = `version: 1
network:
  mode: path
  path: {listen_host: 127.0.0.1, advertise_host: ADVERTISE}
sources:
  default: {file: FIXTURE, fps: 15}
  alt: {file: FIXTURE, fps: 30}
defaults:
  source: default
  auth: {user: admin, password: admin}
cameras:
  - name: gate
    count: 2
    auth: {password: gatepass}
  - name: back-door
    ip: 172.30.1.50
    auth: none
`

// newTestServer starts a manager with the cameras of baseConfig and returns
// an API server for it.
func newTestServer(t *testing.T, advertise string) (*Server, *camera.Manager, *config.Config) {
	t.Helper()
	ps, err := camera.NewPathStrategy(camera.PathOptions{
		Address: "127.0.0.1:0", HTTPAddress: "127.0.0.1:0", AdvertiseHost: advertise, Logger: quiet(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return newTestServerWith(t, advertise, ps)
}

// newTestServerWith is newTestServer with the given endpoint strategy.
func newTestServerWith(t *testing.T, advertise string, strategy camera.Strategy) (*Server, *camera.Manager, *config.Config) {
	t.Helper()
	return newTestServerFrom(t, strings.ReplaceAll(baseConfig, "ADVERTISE", `"`+advertise+`"`), strategy)
}

// newTestServerFrom is newTestServer with the given configuration (FIXTURE
// is replaced by the test stream) and endpoint strategy.
func newTestServerFrom(t *testing.T, body string, strategy camera.Strategy) (*Server, *camera.Manager, *config.Config) {
	t.Helper()
	fixture, err := filepath.Abs("../media/testdata/160x120_15fps_gop15.h264")
	if err != nil {
		t.Fatal(err)
	}
	body = strings.ReplaceAll(body, "FIXTURE", fixture)
	cfg, err := config.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	cams, err := cfg.ResolveCameras()
	if err != nil {
		t.Fatal(err)
	}
	specs, err := camera.LoadSources(cfg.Sources)
	if err != nil {
		t.Fatal(err)
	}
	mgr := camera.NewManager(specs, strategy, camera.WithLogger(quiet()))
	t.Cleanup(mgr.Close)
	for _, c := range cams {
		if _, err := mgr.Add(c); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	now := start
	srv := New(Options{
		Config: cfg, Manager: mgr, Version: "1.2.3", Logger: quiet(),
		Now: func() time.Time { r := now; now = now.Add(90 * time.Second); return r },
	})
	return srv, mgr, cfg
}

type response struct {
	code int
	body []byte
}

// do sends a request to h; a body is sent as application/json.
func do(t *testing.T, h http.Handler, method, target, body string) response {
	t.Helper()
	ct := ""
	if body != "" {
		ct = "application/json"
	}
	return doType(t, h, method, target, ct, body)
}

// doType sends a request with the given Content-Type (none if empty).
func doType(t *testing.T, h http.Handler, method, target, contentType, body string) response {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, target, r)
	req.Host = "cams.example:9000"
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return response{code: rec.Code, body: rec.Body.Bytes()}
}

func decode[T any](t *testing.T, r response, wantCode int) T {
	t.Helper()
	if r.code != wantCode {
		t.Fatalf("status %d, want %d (body %s)", r.code, wantCode, r.body)
	}
	var v T
	if err := json.Unmarshal(r.body, &v); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
	return v
}

func names(cams []Camera) []string {
	out := make([]string, 0, len(cams))
	for _, c := range cams {
		out = append(out, c.Name)
	}
	return out
}

func managerNames(m *camera.Manager) []string {
	var out []string
	for _, c := range m.List() {
		out = append(out, c.Name())
	}
	return out
}

func TestStatus(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	st := decode[Status](t, do(t, srv, "GET", "/api/v1/status", ""), http.StatusOK)
	if st.Version != "1.2.3" || st.Mode != "path" || st.API != "127.0.0.1:9000" {
		t.Errorf("header = %+v", st)
	}
	if st.UptimeSeconds != 90 {
		t.Errorf("uptime = %v, want 90", st.UptimeSeconds)
	}
	if want := []string{"gate-01", "gate-02", "back-door"}; !slices.Equal(names(st.Cameras), want) {
		t.Errorf("cameras = %v, want %v", names(st.Cameras), want)
	}
	if st.Summary != (Summary{Cameras: 3, Running: 3}) {
		t.Errorf("summary = %+v", st.Summary)
	}
	c := st.Cameras[0]
	// No advertise_host: the host comes from the request.
	if c.Address != "cams.example" || !strings.HasPrefix(c.RTSPURL, "rtsp://cams.example:") ||
		!strings.HasSuffix(c.RTSPURL, "/gate-01/stream1") || c.State != "running" || c.Source != "default" {
		t.Errorf("camera = %+v", c)
	}
	if !strings.HasPrefix(c.ONVIFURL, "http://cams.example:") || !strings.HasSuffix(c.ONVIFURL, "/onvif/gate-01/device_service") ||
		!strings.HasPrefix(c.SnapshotURL, "http://cams.example:") || !strings.HasSuffix(c.SnapshotURL, "/gate-01/snapshot.jpg") {
		t.Errorf("camera ONVIF / snapshot = %q / %q", c.ONVIFURL, c.SnapshotURL)
	}
	if want := fmt.Sprintf("http://cams.example:%d/", c.ONVIFPort); c.ONVIFPort == 0 || !strings.HasPrefix(c.ONVIFURL, want) {
		t.Errorf("camera ONVIF port = %d, URL %q", c.ONVIFPort, c.ONVIFURL)
	}
}

func TestListAdvertisedHost(t *testing.T) {
	srv, _, _ := newTestServer(t, "10.1.2.3")
	l := decode[CameraList](t, do(t, srv, "GET", "/api/v1/cameras", ""), http.StatusOK)
	if len(l.Cameras) != 3 {
		t.Fatalf("cameras = %v", l.Cameras)
	}
	if c := l.Cameras[2]; c.Address != "10.1.2.3" || !strings.HasPrefix(c.RTSPURL, "rtsp://10.1.2.3:") ||
		!strings.HasPrefix(c.ONVIFURL, "http://10.1.2.3:") || !strings.HasPrefix(c.SnapshotURL, "http://10.1.2.3:") {
		t.Errorf("camera = %+v", c)
	}
}

func TestGetCamera(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	d := decode[CameraDetail](t, do(t, srv, "GET", "/api/v1/cameras/gate-02", ""), http.StatusOK)
	if d.Name != "gate-02" || d.Auth != (Auth{Enabled: true, User: "admin", Password: "gatepass"}) {
		t.Errorf("detail = %+v", d)
	}
	if d.Device.Manufacturer != config.DefaultManufacturer || d.Device.Serial != config.SerialNumber("gate-02") {
		t.Errorf("device = %+v", d.Device)
	}
	d = decode[CameraDetail](t, do(t, srv, "GET", "/api/v1/cameras/back-door", ""), http.StatusOK)
	if d.IP != "172.30.1.50" || d.Auth.Enabled {
		t.Errorf("detail = %+v", d)
	}

	e := decode[Error](t, do(t, srv, "GET", "/api/v1/cameras/nope", ""), http.StatusNotFound)
	if !strings.Contains(e.Error, "not found") {
		t.Errorf("error = %q", e.Error)
	}
}

func TestAdd(t *testing.T) {
	srv, mgr, _ := newTestServer(t, "")

	// count continues the numbering of the existing gate-01..02.
	l := decode[CameraList](t, do(t, srv, "POST", "/api/v1/cameras",
		`[{"name": "gate", "count": 3, "source": "alt"}, {"name": "lobby", "auth": "none", "device": {"model": "X1"}}]`),
		http.StatusCreated)
	want := []string{"gate-03", "gate-04", "gate-05", "lobby"}
	if !slices.Equal(names(l.Cameras), want) {
		t.Fatalf("added %v, want %v", names(l.Cameras), want)
	}
	if l.Cameras[0].Source != "alt" || l.Cameras[0].State != "running" {
		t.Errorf("gate-03 = %+v", l.Cameras[0])
	}
	if got := managerNames(mgr); !slices.Equal(got, append([]string{"gate-01", "gate-02", "back-door"}, want...)) {
		t.Errorf("manager has %v", got)
	}
	d := decode[CameraDetail](t, do(t, srv, "GET", "/api/v1/cameras/lobby", ""), http.StatusOK)
	if d.Auth.Enabled || d.Device.Model != "X1" || d.Device.Manufacturer != config.DefaultManufacturer {
		t.Errorf("lobby = %+v", d)
	}
	d = decode[CameraDetail](t, do(t, srv, "GET", "/api/v1/cameras/gate-04", ""), http.StatusOK)
	if d.Auth != (Auth{Enabled: true, User: "admin", Password: "admin"}) {
		t.Errorf("gate-04 auth = %+v (defaults expected, not the file's gate spec)", d.Auth)
	}

	// Two count specs with the same prefix in one request number on.
	l = decode[CameraList](t, do(t, srv, "POST", "/api/v1/cameras",
		`[{"name": "cam", "count": 1}, {"name": "cam", "count": 2}]`), http.StatusCreated)
	if want := []string{"cam-01", "cam-02", "cam-03"}; !slices.Equal(names(l.Cameras), want) {
		t.Errorf("added %v, want %v", names(l.Cameras), want)
	}

	// YAML is accepted too (JSON is a subset of it).
	l = decode[CameraList](t, doType(t, srv, "POST", "/api/v1/cameras", "application/yaml", "- name: yaml-cam\n"), http.StatusCreated)
	if !slices.Equal(names(l.Cameras), []string{"yaml-cam"}) {
		t.Errorf("added %v", names(l.Cameras))
	}
}

func TestAddErrors(t *testing.T) {
	tests := []struct {
		name string
		body string
		code int
		msg  string
	}{
		{"empty array", `[]`, http.StatusBadRequest, "no cameras"},
		{"not an array", `{"name": "x"}`, http.StatusBadRequest, "parse body"},
		{"unknown field", `[{"name": "x", "color": "red"}]`, http.StatusBadRequest, "parse body"},
		{"bad name", `[{"name": "Bad_Name"}]`, http.StatusBadRequest, "must match"},
		{"bad count", `[{"name": "x", "count": 0}]`, http.StatusBadRequest, "count must be"},
		{"unknown source", `[{"name": "x", "source": "nope"}]`, http.StatusBadRequest, "unknown source"},
		{"ip with count", `[{"name": "x", "count": 2, "ip": "172.30.1.9"}]`, http.StatusBadRequest, "ip cannot be combined"},
		{"empty user", `[{"name": "x", "auth": {"user": ""}}]`, http.StatusBadRequest, "user must not be empty"},
		{"duplicate", `[{"name": "gate-01"}]`, http.StatusConflict, "duplicate camera name"},
		{"duplicate in request", `[{"name": "x"}, {"name": "x"}]`, http.StatusConflict, "duplicate camera name"},
		{"duplicate and invalid", `[{"name": "gate-01"}, {"name": "Bad"}]`, http.StatusBadRequest, "duplicate camera name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, mgr, _ := newTestServer(t, "")
			e := decode[Error](t, do(t, srv, "POST", "/api/v1/cameras", tt.body), tt.code)
			if !strings.Contains(e.Error, tt.msg) {
				t.Errorf("error = %q, want it to contain %q", e.Error, tt.msg)
			}
			if n := len(mgr.List()); n != 3 {
				t.Errorf("%d cameras after a failed add, want 3", n)
			}
		})
	}
}

func TestAddContentType(t *testing.T) {
	srv, mgr, _ := newTestServer(t, "")
	for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x", "bogus;;"} {
		e := decode[Error](t, doType(t, srv, "POST", "/api/v1/cameras", ct, `[{"name": "x"}]`), http.StatusUnsupportedMediaType)
		if !strings.Contains(e.Error, "Content-Type") {
			t.Errorf("%q: error = %q", ct, e.Error)
		}
	}
	if n := len(mgr.List()); n != 3 {
		t.Fatalf("%d cameras after rejected adds, want 3", n)
	}
	for i, ct := range []string{"application/json; charset=utf-8", "application/yaml", "application/x-yaml", "text/yaml"} {
		body := fmt.Sprintf("- name: ok-%d\n", i)
		decode[CameraList](t, doType(t, srv, "POST", "/api/v1/cameras", ct, body), http.StatusCreated)
	}
}

func TestAddBodyTooLarge(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	body := `[{"name": "x", "auth": {"password": "` + strings.Repeat("a", maxBodyBytes) + `"}}]`
	decode[Error](t, do(t, srv, "POST", "/api/v1/cameras", body), http.StatusRequestEntityTooLarge)
}

// failingStrategy is a camera.Strategy whose Attach fails from the failAt-th
// call (1-based) on.
type failingStrategy struct {
	mu       sync.Mutex
	attached int
	failAt   int
	detached []string
}

func (f *failingStrategy) Attach(cam *camera.Camera) (camera.Attachment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attached++
	if f.attached >= f.failAt {
		return nil, errors.New("attach failed")
	}
	return &fakeAttachment{f: f, name: cam.Name()}, nil
}

func (f *failingStrategy) Close() {}

func (f *failingStrategy) detachedNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.detached)
}

type fakeAttachment struct {
	f    *failingStrategy
	name string
}

func (a *fakeAttachment) Endpoint() camera.Endpoint {
	return camera.Endpoint{Host: "fake", RTSPPort: 554, RTSPPath: "/" + a.name + "/stream1"}
}
func (a *fakeAttachment) Sessions() int { return 0 }
func (a *fakeAttachment) DropSessions() {}
func (a *fakeAttachment) Detach() {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	a.f.detached = append(a.f.detached, a.name)
}

func TestAddRollsBack(t *testing.T) {
	// 3 cameras from the configuration, then the 3rd camera of the request
	// (6th Attach) fails.
	fs := &failingStrategy{failAt: 6}
	srv, mgr, _ := newTestServerWith(t, "", fs)
	before := managerNames(mgr)

	e := decode[Error](t, do(t, srv, "POST", "/api/v1/cameras", `[{"name": "gate", "count": 3}]`), http.StatusInternalServerError)
	if !strings.Contains(e.Error, "attach failed") {
		t.Errorf("error = %q", e.Error)
	}
	if got := managerNames(mgr); !slices.Equal(got, before) {
		t.Errorf("cameras after a failed add = %v, want %v", got, before)
	}
	if got, want := fs.detachedNames(), []string{"gate-03", "gate-04"}; !slices.Equal(got, want) {
		t.Errorf("detached %v, want %v", got, want)
	}
	r := do(t, srv, "GET", "/api/v1/config", "")
	if strings.Contains(string(r.body), "gate-03") || strings.Contains(string(r.body), "gate-04") {
		t.Errorf("rolled back cameras are exported:\n%s", r.body)
	}
}

// ipLikeStrategy attaches cameras like ip mode: the fixed IP of a camera,
// or the next address of 172.30.1.0/24 from .1 on, on the default ports.
type ipLikeStrategy struct {
	mu   sync.Mutex
	next int
}

func (s *ipLikeStrategy) Attach(cam *camera.Camera) (camera.Attachment, error) {
	ip := cam.Config().IP.String()
	if !cam.Config().IP.IsValid() {
		s.mu.Lock()
		s.next++
		ip = fmt.Sprintf("172.30.1.%d", s.next)
		s.mu.Unlock()
	}
	ep := camera.Endpoint{Host: ip, RTSPPort: 554, RTSPPath: "/stream1", HTTPPort: 80, ONVIFPath: "/onvif"}
	if cam.Snapshot() != nil {
		ep.SnapshotPath = "/snapshot.jpg"
	}
	return staticAttachment(ep), nil
}

func (s *ipLikeStrategy) Close() {}

type staticAttachment camera.Endpoint

func (a staticAttachment) Endpoint() camera.Endpoint { return camera.Endpoint(a) }
func (a staticAttachment) Sessions() int             { return 0 }
func (a staticAttachment) DropSessions()             {}
func (a staticAttachment) Detach()                   {}

func TestIPMode(t *testing.T) {
	body := strings.Replace(baseConfig, "  mode: path\n  path: {listen_host: 127.0.0.1, advertise_host: ADVERTISE}\n",
		"  mode: ip\n  ip: {interface: eth0, pool: 172.30.1.0/24, prefix_len: 16}\n", 1)
	srv, _, _ := newTestServerFrom(t, body, &ipLikeStrategy{})

	st := decode[Status](t, do(t, srv, "GET", "/api/v1/status", ""), http.StatusOK)
	want := map[string]string{"gate-01": "172.30.1.1", "gate-02": "172.30.1.2", "back-door": "172.30.1.50"}
	for _, c := range st.Cameras {
		ip := want[c.Name]
		if c.Address != ip || c.RTSPURL != "rtsp://"+ip+"/stream1" ||
			c.ONVIFURL != "http://"+ip+"/onvif/device_service" || c.ONVIFPort != 80 || c.SnapshotURL != "http://"+ip+"/snapshot.jpg" {
			t.Errorf("camera = %+v, want address %s", c, ip)
		}
	}
	// The detail shows the address in use, allocated from the pool or fixed.
	for name, ip := range want {
		d := decode[CameraDetail](t, do(t, srv, "GET", "/api/v1/cameras/"+name, ""), http.StatusOK)
		if d.IP != ip || d.Address != ip {
			t.Errorf("%s: ip %q, address %q, want %s", name, d.IP, d.Address, ip)
		}
	}
	// A pool address is not exported as a fixed one.
	r := do(t, srv, "GET", "/api/v1/config", "")
	if strings.Contains(string(r.body), "172.30.1.1\n") || !strings.Contains(string(r.body), "172.30.1.50") {
		t.Errorf("exported:\n%s", r.body)
	}
}

func TestHTTPURL(t *testing.T) {
	for _, tt := range []struct {
		host string
		port int
		want string
	}{
		{"10.0.0.1", 80, "http://10.0.0.1/x"},
		{"10.0.0.1", 8080, "http://10.0.0.1:8080/x"},
		{"::1", 80, "http://[::1]/x"},
		{"::1", 8080, "http://[::1]:8080/x"},
	} {
		if got := httpURL(tt.host, tt.port, "/x"); got != tt.want {
			t.Errorf("httpURL(%q, %d) = %q, want %q", tt.host, tt.port, got, tt.want)
		}
	}
}

func TestAddCountWithSingleIP(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	l := decode[CameraList](t, do(t, srv, "POST", "/api/v1/cameras", `[{"name": "x", "count": 1, "ip": "172.30.1.9"}]`), http.StatusCreated)
	if !slices.Equal(names(l.Cameras), []string{"x-01"}) {
		t.Errorf("added %v", names(l.Cameras))
	}
}

func TestRemove(t *testing.T) {
	srv, mgr, _ := newTestServer(t, "")
	r := decode[Removed](t, do(t, srv, "DELETE", "/api/v1/cameras/gate-01", ""), http.StatusOK)
	if !slices.Equal(r.Removed, []string{"gate-01"}) {
		t.Errorf("removed %v", r.Removed)
	}
	if _, ok := mgr.Get("gate-01"); ok {
		t.Error("gate-01 still exists")
	}
	decode[Error](t, do(t, srv, "DELETE", "/api/v1/cameras/gate-01", ""), http.StatusNotFound)

	// The name can be reused.
	decode[CameraList](t, do(t, srv, "POST", "/api/v1/cameras", `[{"name": "gate-01"}]`), http.StatusCreated)
}

func TestRemoveMatch(t *testing.T) {
	srv, mgr, _ := newTestServer(t, "")
	decode[CameraList](t, do(t, srv, "POST", "/api/v1/cameras", `[{"name": "gate", "count": 2}]`), http.StatusCreated)

	r := decode[Removed](t, do(t, srv, "DELETE", "/api/v1/cameras?match=gate-0%5B13%5D", ""), http.StatusOK)
	if !slices.Equal(r.Removed, []string{"gate-01", "gate-03"}) {
		t.Errorf("removed %v", r.Removed)
	}
	r = decode[Removed](t, do(t, srv, "DELETE", "/api/v1/cameras?match=nothing-*", ""), http.StatusOK)
	if r.Removed == nil || len(r.Removed) != 0 {
		t.Errorf("removed %#v, want an empty list", r.Removed)
	}
	r = decode[Removed](t, do(t, srv, "DELETE", "/api/v1/cameras?match=*", ""), http.StatusOK)
	if !slices.Equal(r.Removed, []string{"gate-02", "back-door", "gate-04"}) {
		t.Errorf("removed %v", r.Removed)
	}
	if n := len(mgr.List()); n != 0 {
		t.Errorf("%d cameras left", n)
	}

	decode[Error](t, do(t, srv, "DELETE", "/api/v1/cameras", ""), http.StatusBadRequest)
	decode[Error](t, do(t, srv, "DELETE", "/api/v1/cameras?match=%5B", ""), http.StatusBadRequest)
}

func TestConfigExport(t *testing.T) {
	srv, _, orig := newTestServer(t, "")
	decode[CameraList](t, do(t, srv, "POST", "/api/v1/cameras",
		`[{"name": "gate", "count": 2, "faults": {"steps": [{"after": "1s", "offline": {}}]}}, {"name": "lobby", "source": "alt"}]`),
		http.StatusCreated)
	decode[Removed](t, do(t, srv, "DELETE", "/api/v1/cameras/gate-01", ""), http.StatusOK)

	r := do(t, srv, "GET", "/api/v1/config", "")
	if r.code != http.StatusOK {
		t.Fatalf("status %d: %s", r.code, r.body)
	}
	if strings.Contains(string(r.body), "count") {
		t.Errorf("exported config uses count:\n%s", r.body)
	}
	cfg, err := config.Parse(r.body)
	if err != nil {
		t.Fatalf("exported config does not parse: %v\n%s", err, r.body)
	}
	cams, err := cfg.ResolveCameras()
	if err != nil {
		t.Fatalf("exported config does not resolve: %v\n%s", err, r.body)
	}
	got := make(map[string]config.ResolvedCamera)
	var order []string
	for _, c := range cams {
		got[c.Name] = c
		order = append(order, c.Name)
	}
	if want := []string{"gate-02", "back-door", "gate-03", "gate-04", "lobby"}; !slices.Equal(order, want) {
		t.Fatalf("exported cameras %v, want %v\n%s", order, want, r.body)
	}
	// Settings stay unmerged: gate-02 keeps its own password and inherits
	// the user from defaults; the runtime cameras inherit both.
	if a := got["gate-02"].Auth; a.User != "admin" || a.Password != "gatepass" {
		t.Errorf("gate-02 auth = %+v", a)
	}
	if a := got["gate-03"].Auth; a.Password != "admin" {
		t.Errorf("gate-03 auth = %+v", a)
	}
	if got["back-door"].IP.String() != "172.30.1.50" || got["back-door"].Auth.Enabled {
		t.Errorf("back-door = %+v", got["back-door"])
	}
	if got["lobby"].Source != "alt" {
		t.Errorf("lobby source = %q", got["lobby"].Source)
	}
	if f := got["gate-04"].Faults; len(f.Steps) != 1 {
		t.Errorf("gate-04 faults = %+v\n%s", f, r.body)
	}
	// The rest of the configuration is kept.
	if cfg.Network != orig.Network || cfg.Defaults.Source == nil || *cfg.Defaults.Source != "default" ||
		len(cfg.Sources) != 2 || cfg.ONVIF != orig.ONVIF {
		t.Errorf("exported config = %+v", cfg)
	}
}

func TestConfigExportOmitsCount(t *testing.T) {
	// A camera that started from count: 1 together with a fixed IP keeps
	// the IP but not the count.
	srv, _, _ := newTestServer(t, "")
	decode[CameraList](t, do(t, srv, "POST", "/api/v1/cameras", `[{"name": "x", "count": 1, "ip": "172.30.1.9"}]`), http.StatusCreated)
	r := do(t, srv, "GET", "/api/v1/config", "")
	cfg, err := config.Parse(r.body)
	if err != nil {
		t.Fatal(err)
	}
	last := cfg.Cameras[len(cfg.Cameras)-1]
	if last.Name != "x-01" || last.Count != nil || last.IP != "172.30.1.9" {
		t.Errorf("exported %+v", last)
	}
}

func TestConfigExportQuotesStrings(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	decode[CameraList](t, do(t, srv, "POST", "/api/v1/cameras", `[{"name": "x", "auth": {"password": ".inf"}, "device": {"model": "null"}}]`), http.StatusCreated)
	r := do(t, srv, "GET", "/api/v1/config", "")
	cfg, err := config.Parse(r.body)
	if err != nil {
		t.Fatal(err)
	}
	last := cfg.Cameras[len(cfg.Cameras)-1]
	if *last.Auth.Password != ".inf" || *last.Device.Model != "null" {
		t.Errorf("exported %q / %q:\n%s", *last.Auth.Password, *last.Device.Model, r.body)
	}
}

func TestFault(t *testing.T) {
	srv, mgr, _ := newTestServer(t, "")
	const url = "/api/v1/cameras/gate-01/fault"

	c := decode[Camera](t, do(t, srv, "PUT", url, `{"loss": {"rate": 0.05}, "for": "1h"}`), http.StatusOK)
	if c.Name != "gate-01" || c.State != StateFaulted || len(c.Faults) != 1 {
		t.Fatalf("response = %+v", c)
	}
	f := c.Faults[0]
	if f.Kind != fault.KindLoss || f.Source != fault.SourceRuntime || f.Fault.Loss == nil || f.Fault.Loss.Rate != 0.05 ||
		f.Remaining <= 0 || f.Remaining.D() > time.Hour || f.Until.IsZero() {
		t.Errorf("fault = %+v", f)
	}

	// YAML is accepted too, and faults of other kinds are kept.
	c = decode[Camera](t, doType(t, srv, "PUT", url, "application/yaml", "freeze:\n"), http.StatusOK)
	if len(c.Faults) != 2 || c.Faults[0].Kind != fault.KindFreeze || !c.Faults[0].Until.IsZero() {
		t.Errorf("faults = %+v", c.Faults)
	}

	st := decode[Status](t, do(t, srv, "GET", "/api/v1/status", ""), http.StatusOK)
	if st.Summary.Cameras != 3 || st.Summary.Running != 2 || st.Summary.Faulted != 1 {
		t.Errorf("summary = %+v", st.Summary)
	}
	if got := st.Cameras[1]; got.State != "running" || got.Faults == nil || len(got.Faults) != 0 {
		t.Errorf("gate-02 = %+v, want running with faults: []", got)
	}
	if d := decode[CameraDetail](t, do(t, srv, "GET", "/api/v1/cameras/gate-01", ""), http.StatusOK); len(d.Faults) != 2 || d.Scenario != nil {
		t.Errorf("detail = %+v", d)
	}

	c = decode[Camera](t, do(t, srv, "DELETE", url, ""), http.StatusOK)
	if c.State != "running" || len(c.Faults) != 0 {
		t.Errorf("after DELETE: %+v", c)
	}

	for _, tc := range []struct {
		name, target, contentType, body string
		want                            int
	}{
		{"no fault", url, "application/json", `{}`, 400},
		{"unknown fault", url, "application/json", `{"bogus": {}}`, 400},
		{"unknown parameter", url, "application/json", `{"loss": {"rate": 0.1, "x": 1}}`, 400},
		{"null parameters", url, "application/json", `{"loss": null}`, 400},
		{"invalid parameter", url, "application/json", `{"loss": {"rate": 2}}`, 400},
		{"negative for", url, "application/json", `{"freeze": {}, "for": "-1s"}`, 400},
		{"not an object", url, "application/json", `[]`, 400},
		{"empty body", url, "application/json", "", 400},
		{"content type", url, "text/plain", `{"freeze": {}}`, 415},
		{"unknown camera", "/api/v1/cameras/nope/fault", "application/json", `{"freeze": {}}`, 404},
	} {
		if r := doType(t, srv, "PUT", tc.target, tc.contentType, tc.body); r.code != tc.want {
			t.Errorf("%s: status %d, want %d (%s)", tc.name, r.code, tc.want, r.body)
		}
	}
	if r := do(t, srv, "DELETE", "/api/v1/cameras/nope/fault", ""); r.code != http.StatusNotFound {
		t.Errorf("DELETE on unknown camera: status %d", r.code)
	}
	if cam, _ := mgr.Get("gate-01"); len(cam.Info().Faults) != 0 {
		t.Errorf("rejected requests left faults: %+v", cam.Info().Faults)
	}
}

// TestFaultScenario: cameras added with a scenario start it, report it and
// export it; clearing does not stop it, and runtime faults are not exported.
func TestFaultScenario(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	const spec = `[{"name": "x", "faults": {"loop": true, "steps": [
		{"after": "0s", "onvif_error": {"reason": "a\nb: c\n"}, "for": "1h"}]}}]`
	added := decode[CameraList](t, do(t, srv, "POST", "/api/v1/cameras", spec), http.StatusCreated)
	if c := added.Cameras[0]; c.State != StateFaulted || len(c.Faults) != 1 || c.Faults[0].Source != fault.SourceScenario {
		t.Fatalf("added = %+v", c)
	}
	decode[Camera](t, do(t, srv, "PUT", "/api/v1/cameras/x/fault", `{"freeze": {}}`), http.StatusOK)
	d := decode[CameraDetail](t, do(t, srv, "GET", "/api/v1/cameras/x", ""), http.StatusOK)
	if d.Scenario == nil || !d.Scenario.Schedule.Loop || len(d.Scenario.Schedule.Steps) != 1 || d.Scenario.StartedAt.IsZero() {
		t.Errorf("scenario = %+v", d.Scenario)
	}
	if c := decode[Camera](t, do(t, srv, "DELETE", "/api/v1/cameras/x/fault", ""), http.StatusOK); len(c.Faults) != 1 {
		t.Errorf("after DELETE: %+v, want the scenario fault", c.Faults)
	}

	r := do(t, srv, "GET", "/api/v1/config", "")
	cfg, err := config.Parse(r.body)
	if err != nil {
		t.Fatalf("exported config: %v\n%s", err, r.body)
	}
	sc := cfg.Cameras[len(cfg.Cameras)-1].Faults
	if sc == nil || len(sc.Steps) != 1 || sc.Steps[0].Freeze != nil || sc.Steps[0].ONVIFError.Reason != "a\nb: c\n" {
		t.Errorf("exported scenario = %+v\n%s", sc, r.body)
	}

	// An invalid scenario is rejected before anything is added.
	bad := `[{"name": "y", "faults": {"steps": [{"after": "0s", "loss": {"rate": 7}}]}}]`
	decode[Error](t, do(t, srv, "POST", "/api/v1/cameras", bad), http.StatusBadRequest)
}

func TestUnknownRoute(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	if r := do(t, srv, "GET", "/api/v2/status", ""); r.code != http.StatusNotFound {
		t.Errorf("unknown path: status %d", r.code)
	}
	if r := do(t, srv, "PATCH", "/api/v1/cameras", ""); r.code != http.StatusMethodNotAllowed {
		t.Errorf("PATCH: status %d", r.code)
	}
}

func TestStartClose(t *testing.T) {
	srv, _, _ := newTestServer(t, "")
	addr, err := srv.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr.String()+"/api/v1/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status %d", resp.StatusCode)
	}
	http.DefaultClient.CloseIdleConnections()
	srv.Close()
	srv.Close() // a second call must not block
}
