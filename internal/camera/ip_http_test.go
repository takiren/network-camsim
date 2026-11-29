package camera

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"

	"github.com/takiren/network-camsim/internal/config"
)

// freeTCPPortOn returns a TCP port that was free on host a moment ago.
func freeTCPPortOn(t *testing.T, host string) int {
	t.Helper()
	l, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// newIPHTTPTestManager returns an ip-mode manager with ONVIF/HTTP on fixed
// ports. Source "a" has a snapshot, "nosnap" has none.
func newIPHTTPTestManager(t *testing.T, pool string, prefixLen int) (*Manager, *fakeAliases, int, int) {
	t.Helper()
	rtspPort, httpPort := freeTCPPortOn(t, "127.0.0.1"), freeTCPPortOn(t, "127.0.0.1")
	specs, err := LoadSources(map[string]config.Source{
		"a":      {File: fixture, FPS: 15, Snapshot: snapshotFixture},
		"nosnap": {File: noSnapFixture, FPS: 15, Snapshot: config.DefaultSnapshotPath(noSnapFixture)},
	})
	if err != nil {
		t.Fatal(err)
	}
	fa := newFakeAliases()
	s, err := NewIPStrategy(IPOptions{
		Pool:      mustPool(t, pool),
		Aliases:   fa,
		PrefixLen: prefixLen,
		RTSPPort:  rtspPort,
		HTTP:      &IPHTTPOptions{Port: httpPort},
		Logger:    quiet(),
	})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(specs, s, WithLogger(quiet()))
	t.Cleanup(m.Close)
	return m, fa, rtspPort, httpPort
}

// TestIPStrategyONVIF: in ip mode every camera serves ONVIF at
// <ip>:<onvif.port>/onvif/... and its snapshot at /snapshot.jpg, and the
// advertised URLs use the camera's address whatever the Host header says.
func TestIPStrategyONVIF(t *testing.T) {
	m, fa, rtspPort, httpPort := newIPHTTPTestManager(t, "127.0.0.1/32", 32)
	c, err := m.Add(authCam("entrance", "a"))
	if err != nil {
		t.Fatal(err)
	}
	ep := c.Endpoint()
	want := Endpoint{
		Host: "127.0.0.1", RTSPPort: rtspPort, RTSPPath: "/stream1",
		HTTPPort: httpPort, ONVIFPath: "/onvif", SnapshotPath: "/snapshot.jpg",
	}
	if ep != want {
		t.Errorf("endpoint = %+v, want %+v", ep, want)
	}
	base := "http://127.0.0.1:" + strconv.Itoa(httpPort)
	hp := "127.0.0.1:" + strconv.Itoa(httpPort)

	r := soapCall(t, base+"/onvif/device_service", "other.example:8080", "",
		`<tds:GetServices><tds:IncludeCapability>false</tds:IncludeCapability></tds:GetServices>`)
	for _, x := range []string{"http://" + hp + "/onvif/device_service", "http://" + hp + "/onvif/media_service"} {
		if !strings.Contains(r.body, "<tds:XAddr>"+x+"</tds:XAddr>") {
			t.Errorf("GetServices lacks XAddr %s:\n%s", x, r.body)
		}
	}

	r = soapCall(t, base+"/onvif/device_service", "", wsseHeader("admin", "pw"), `<tds:GetDeviceInformation/>`)
	if r.status != http.StatusOK || element(t, r.body, "tds:Model") != "M1" {
		t.Errorf("GetDeviceInformation: status %d\n%s", r.status, r.body)
	}

	r = soapCall(t, base+"/onvif/media_service", "", wsseHeader("admin", "pw"),
		`<trt:GetStreamUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetStreamUri>`)
	uri := element(t, r.body, "tt:Uri")
	if want := "rtsp://127.0.0.1:" + strconv.Itoa(rtspPort) + "/stream1"; uri != want {
		t.Fatalf("stream URI = %q, want %q", uri, want)
	}
	playOnce(t, strings.Replace(uri, "rtsp://", "rtsp://admin:pw@", 1), gortsplib.ProtocolTCP)

	r = soapCall(t, base+"/onvif/media_service", "", wsseHeader("admin", "pw"),
		`<trt:GetSnapshotUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetSnapshotUri>`)
	if got := element(t, r.body, "tt:Uri"); got != base+"/snapshot.jpg" {
		t.Errorf("snapshot URI = %q", got)
	}
	r = httpGet(t, http.MethodGet, base+"/snapshot.jpg", "")
	challenge := r.header.Get("WWW-Authenticate")
	if r.status != http.StatusUnauthorized {
		t.Fatalf("snapshot without credentials: status %d", r.status)
	}
	r = httpGet(t, http.MethodGet, base+"/snapshot.jpg", digestGET(challenge, "admin", "pw", "/snapshot.jpg"))
	snap, err := os.ReadFile(snapshotFixture)
	if err != nil {
		t.Fatal(err)
	}
	if r.status != http.StatusOK || r.header.Get("Content-Type") != "image/jpeg" || r.body != string(snap) {
		t.Errorf("snapshot: status %d, type %q, %d bytes", r.status, r.header.Get("Content-Type"), len(r.body))
	}
	// Path-mode paths are not served.
	for _, p := range []string{"/onvif/entrance/device_service", "/entrance/snapshot.jpg", "/"} {
		if r := httpGet(t, http.MethodGet, base+p, ""); r.status != http.StatusNotFound {
			t.Errorf("GET %s: status %d, want 404", p, r.status)
		}
	}

	// Remove stops the camera's HTTP server.
	if err := m.Remove("entrance"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(base + "/snapshot.jpg")
	if err == nil {
		resp.Body.Close()
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("GET after Remove: error = %v, want connection refused", err)
	}
	if got := fa.current(); len(got) != 0 {
		t.Errorf("aliases after Remove = %v", got)
	}

	// Without a snapshot file there is no snapshot path.
	c, err = m.Add(cam("blind", "nosnap"))
	if err != nil {
		t.Fatal(err)
	}
	if p := c.Endpoint().SnapshotPath; p != "" {
		t.Errorf("SnapshotPath = %q", p)
	}
	if r := httpGet(t, http.MethodGet, base+"/snapshot.jpg", ""); r.status != http.StatusNotFound {
		t.Errorf("snapshot of a camera without one: status %d", r.status)
	}
}

func TestIPStrategyHTTPRollback(t *testing.T) {
	rtspPort := freeTCPPortOn(t, "127.0.0.1")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	pool := mustPool(t, "127.0.0.1/32")
	m, fa := newIPTestManager(t, IPOptions{
		Pool: pool, PrefixLen: 32, RTSPPort: rtspPort,
		HTTP: &IPHTTPOptions{Port: l.Addr().(*net.TCPAddr).Port},
	})
	if _, err := m.Add(cam("x", "a")); err == nil {
		t.Fatal("Add succeeded on a busy HTTP port")
	}
	if len(fa.added) != 1 || len(fa.current()) != 0 {
		t.Errorf("alias not removed: added %v, current %v", fa.added, fa.current())
	}
	if _, err := pool.Allocate(); err != nil {
		t.Errorf("address not returned to the pool: %v", err)
	}
	// The RTSP server was closed: its port is free again.
	l2, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(rtspPort))
	if err != nil {
		t.Errorf("RTSP port still in use: %v", err)
	} else {
		l2.Close()
	}
}

func TestIPStrategyHTTPNeedsFixedPorts(t *testing.T) {
	for _, o := range []IPOptions{
		{RTSPPort: 0, HTTP: &IPHTTPOptions{Port: 80}},
		{RTSPPort: 554, HTTP: &IPHTTPOptions{Port: 0}},
	} {
		o.Pool, o.Aliases, o.PrefixLen = mustPool(t, "127.0.0.1/32"), newFakeAliases(), 32
		if _, err := NewIPStrategy(o); err == nil {
			t.Errorf("NewIPStrategy(rtsp %d, http %d) succeeded", o.RTSPPort, o.HTTP.Port)
		}
	}
}

func TestIPOptionsHTTPFromConfig(t *testing.T) {
	cfg, err := config.Parse([]byte("version: 1\nnetwork: {mode: ip}\nonvif: {auth_time_tolerance: 30s}\n"))
	if err != nil {
		t.Fatal(err)
	}
	o := IPOptionsFromConfig(cfg, nil)
	if o.HTTP == nil || o.HTTP.Port != 80 || o.HTTP.AuthTimeTolerance != 30*time.Second {
		t.Errorf("HTTP options = %+v", o.HTTP)
	}
	// The default ports are left out of advertised URLs.
	ep := Endpoint{Host: "172.30.1.5", RTSPPort: o.RTSPPort, RTSPPath: "/stream1", HTTPPort: o.HTTP.Port, ONVIFPath: "/onvif"}
	if got := ep.HTTPURL("ignored", ep.ONVIFPath+deviceServicePath); got != "http://172.30.1.5/onvif/device_service" {
		t.Errorf("device service URL = %q", got)
	}
	if got := ep.RTSPURL("ignored"); got != "rtsp://172.30.1.5/stream1" {
		t.Errorf("stream URL = %q", got)
	}
}

// TestIPStrategyONVIFMultipleCameras binds the HTTP servers of several
// cameras to the same port on different loopback addresses (Linux only).
func TestIPStrategyONVIFMultipleCameras(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs 127.0.0.0/8 on the loopback interface (Linux)")
	}
	m, fa, rtspPort, httpPort := newIPHTTPTestManager(t, "127.0.0.0/29", 8)
	names := []string{"gate-01", "gate-02", "gate-03"}
	for _, n := range names {
		if _, err := m.Add(cam(n, "a")); err != nil {
			t.Fatal(err)
		}
	}
	for i, n := range names {
		ip := netip.AddrFrom4([4]byte{127, 0, 0, byte(i + 1)}).String()
		base := "http://" + net.JoinHostPort(ip, strconv.Itoa(httpPort))
		r := soapCall(t, base+"/onvif/device_service", "", "", `<tds:GetHostname/>`)
		if got := element(t, r.body, "tt:Name"); got != n {
			t.Errorf("%s: GetHostname = %q, want %q", ip, got, n)
		}
		r = soapCall(t, base+"/onvif/media_service", "", "", `<trt:GetStreamUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetStreamUri>`)
		uri := element(t, r.body, "tt:Uri")
		if want := "rtsp://" + net.JoinHostPort(ip, strconv.Itoa(rtspPort)) + "/stream1"; uri != want {
			t.Errorf("%s: stream URI = %q, want %q", ip, uri, want)
		}
		playOnce(t, uri, gortsplib.ProtocolTCP)
		if r := httpGet(t, http.MethodGet, base+"/snapshot.jpg", ""); r.status != http.StatusOK {
			t.Errorf("%s: snapshot status %d", ip, r.status)
		}
	}
	if n := len(fa.current()); n != len(names) {
		t.Errorf("%d aliases, want %d", n, len(names))
	}
}
