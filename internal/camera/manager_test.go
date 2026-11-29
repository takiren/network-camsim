package camera

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"
	"go.uber.org/goleak"

	"github.com/takiren/network-camsim/internal/config"
)

const fixture = "../media/testdata/160x120_15fps_gop15.h264"

const timeout = 10 * time.Second

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newTestManager(t *testing.T) (*Manager, *PathStrategy) {
	t.Helper()
	specs, err := LoadSources(map[string]config.Source{
		"a": {File: fixture, FPS: 15},
		"b": {File: fixture, FPS: 30},
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := NewPathStrategy(PathOptions{Address: "127.0.0.1:0", AdvertiseHost: "cams.test", Logger: quiet()})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(specs, ps, WithLogger(quiet()))
	t.Cleanup(m.Close)
	return m, ps
}

func cam(name, source string) config.ResolvedCamera {
	return config.ResolvedCamera{Name: name, Source: source}
}

func (m *Manager) runningSources() map[string]int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]int{}
	for k, rs := range m.running {
		out[k] = rs.refs
	}
	return out
}

func TestLoadSources(t *testing.T) {
	if _, err := LoadSources(map[string]config.Source{"x": {File: fixture, FPS: 12.5}}); err == nil {
		t.Error("fractional fps accepted")
	}
	_, err := LoadSources(map[string]config.Source{"x": {File: "missing.h264", FPS: 15}})
	if err == nil || !strings.Contains(err.Error(), `source "x"`) {
		t.Errorf("missing file error = %v", err)
	}
}

func TestAddRemove(t *testing.T) {
	m, ps := newTestManager(t)

	c1, err := m.Add(cam("entrance", "a"))
	if err != nil {
		t.Fatal(err)
	}
	if c1.State() != StateRunning {
		t.Errorf("state = %s, want running", c1.State())
	}
	ep := c1.Endpoint()
	wantURL := "rtsp://cams.test:" + portOf(ps) + "/entrance/stream1"
	if got := ep.RTSPURL("ignored"); got != wantURL {
		t.Errorf("RTSPURL = %q, want %q", got, wantURL)
	}
	if _, err := m.Add(cam("gate-01", "a")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(cam("back", "b")); err != nil {
		t.Fatal(err)
	}

	// One media.Source per source key, shared by the cameras using it.
	if got := m.runningSources(); got["a"] != 2 || got["b"] != 1 || len(got) != 2 {
		t.Errorf("running sources = %v", got)
	}
	if c, _ := m.Get("gate-01"); c.Source() != c1.Source() {
		t.Error("cameras on the same source do not share the media.Source")
	}

	if _, err := m.Add(cam("entrance", "b")); !errors.Is(err, config.ErrDuplicateName) {
		t.Errorf("duplicate Add error = %v", err)
	}
	if _, err := m.Add(cam("x", "nope")); !errors.Is(err, ErrUnknownSource) {
		t.Errorf("unknown source error = %v", err)
	}

	var names []string
	for _, c := range m.List() {
		names = append(names, c.Name())
	}
	if got := strings.Join(names, ","); got != "entrance,gate-01,back" {
		t.Errorf("List = %s", got)
	}

	if err := m.Remove("back"); err != nil {
		t.Fatal(err)
	}
	if got := m.runningSources(); got["b"] != 0 || len(got) != 1 {
		t.Errorf("source b still running after its last camera was removed: %v", got)
	}
	if err := m.Remove("back"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second Remove error = %v", err)
	}
	if _, ok := m.Get("back"); ok {
		t.Error("removed camera still listed")
	}
	// The name can be reused right away.
	if _, err := m.Add(cam("back", "a")); err != nil {
		t.Fatal(err)
	}

	m.Close()
	if got := m.runningSources(); len(got) != 0 {
		t.Errorf("sources running after Close: %v", got)
	}
	if c1.State() != StateStopped {
		t.Errorf("state after Close = %s", c1.State())
	}
	if _, err := m.Add(cam("late", "a")); !errors.Is(err, ErrClosed) {
		t.Errorf("Add after Close error = %v", err)
	}
}

func portOf(ps *PathStrategy) string {
	s := ps.Addr().String()
	return s[strings.LastIndex(s, ":")+1:]
}

func TestRemoveClosesSessions(t *testing.T) {
	m, ps := newTestManager(t)
	rc := cam("entrance", "a")
	rc.Auth = config.Auth{Enabled: true, User: "admin", Password: "pw"}
	c, err := m.Add(rc)
	if err != nil {
		t.Fatal(err)
	}

	u, err := base.ParseURL("rtsp://admin:pw@" + ps.Addr().String() + c.Endpoint().RTSPPath)
	if err != nil {
		t.Fatal(err)
	}
	proto := gortsplib.ProtocolTCP
	client := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host, Protocol: &proto}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	desc, _, err := client.Describe(u)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SetupAll(desc.BaseURL, desc.Medias); err != nil {
		t.Fatal(err)
	}
	got := make(chan struct{}, 1)
	client.OnPacketRTPAny(func(*description.Media, format.Format, *rtp.Packet) {
		select {
		case got <- struct{}{}:
		default:
		}
	})
	if _, err := client.Play(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
	case <-time.After(timeout):
		t.Fatal("no RTP received")
	}
	if n := c.Sessions(); n != 1 {
		t.Errorf("Sessions = %d, want 1", n)
	}

	if err := m.Remove("entrance"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- client.Wait() }()
	select {
	case err := <-done:
		t.Logf("client ended: %v", err)
	case <-time.After(timeout):
		t.Fatal("session not closed after camera removal")
	}
	if c.State() != StateStopped {
		t.Errorf("state = %s, want stopped", c.State())
	}
}

func TestEndpointURLFallback(t *testing.T) {
	ep := Endpoint{RTSPPort: 8554, RTSPPath: "/x/stream1"}
	if got := ep.RTSPURL("192.0.2.1"); got != "rtsp://192.0.2.1:8554/x/stream1" {
		t.Errorf("RTSPURL = %q", got)
	}
	ep.Host = "::1"
	if got := ep.RTSPURL("ignored"); got != "rtsp://[::1]:8554/x/stream1" {
		t.Errorf("RTSPURL = %q", got)
	}
}

func TestPathOptionsFromConfig(t *testing.T) {
	cfg, err := config.Parse([]byte("version: 1\nnetwork:\n  path:\n    listen_host: 127.0.0.1\n    rtsp_port: 9554\nrtsp:\n  udp_rtp_port: 9000\n"))
	if err != nil {
		t.Fatal(err)
	}
	o := PathOptionsFromConfig(cfg)
	if o.Address != "127.0.0.1:9554" || o.UDPRTPAddress != "127.0.0.1:9000" || o.DisableTCP {
		t.Errorf("options = %+v", o)
	}
	cfg.RTSP.Transports = []string{config.TransportTCP}
	if o := PathOptionsFromConfig(cfg); o.UDPRTPAddress != "" || o.DisableTCP {
		t.Errorf("tcp only: options = %+v", o)
	}
	cfg.RTSP.Transports = []string{config.TransportUDP}
	if o := PathOptionsFromConfig(cfg); o.UDPRTPAddress == "" || !o.DisableTCP {
		t.Errorf("udp only: options = %+v", o)
	}
}

func TestAddRejectsInvalidNames(t *testing.T) {
	m, _ := newTestManager(t)
	for _, name := range []string{"", "Cam", "a/b", "-x", "a b", "a..b"} {
		if _, err := m.Add(cam(name, "a")); err == nil {
			t.Errorf("Add(%q) succeeded", name)
		}
	}
	if n := len(m.List()); n != 0 {
		t.Errorf("%d cameras added", n)
	}
	if got := m.runningSources(); len(got) != 0 {
		t.Errorf("sources started: %v", got)
	}
}
