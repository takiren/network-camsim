package camera

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"

	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/fault"
)

// newPortTestManager returns a port-mode manager on listenHost. Source "a" has
// a snapshot, "nosnap" has none.
func newPortTestManager(t *testing.T, listenHost, advertise string) (*Manager, *PortStrategy) {
	t.Helper()
	specs, err := LoadSources(map[string]config.Source{
		"a":      {File: fixture, FPS: 15, Snapshot: snapshotFixture},
		"nosnap": {File: noSnapFixture, FPS: 15, Snapshot: config.DefaultSnapshotPath(noSnapFixture)},
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewPortStrategy(PortOptions{
		PathOptions: PathOptions{Address: net.JoinHostPort(listenHost, "0"), AdvertiseHost: advertise, Logger: quiet()},
		HTTPHost:    listenHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(specs, s, WithLogger(quiet()))
	t.Cleanup(m.Close)
	return m, s
}

func portCam(name string, port int) config.ResolvedCamera {
	c := authCam(name)
	c.ONVIFPort = port
	return c
}

const (
	getStreamURI   = `<trt:GetStreamUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetStreamUri>`
	getSnapshotURI = `<trt:GetSnapshotUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetSnapshotUri>`
)

// TestPortStrategy: every camera answers on its own port at the same paths,
// advertises its own port and stream, and shares the RTSP port.
func TestPortStrategy(t *testing.T) {
	m, s := newPortTestManager(t, "127.0.0.1", "")
	rtspPort := s.path.port
	ports := map[string]int{"one": freeTCPPortOn(t, "127.0.0.1"), "two": freeTCPPortOn(t, "127.0.0.1")}
	for name, port := range ports {
		c, err := m.Add(portCam(name, port))
		if err != nil {
			t.Fatal(err)
		}
		want := Endpoint{RTSPPort: rtspPort, RTSPPath: "/" + name + "/stream1", HTTPPort: port, ONVIFPath: "/onvif", SnapshotPath: "/snapshot.jpg"}
		if ep := c.Endpoint(); ep != want {
			t.Errorf("endpoint = %+v, want %+v", ep, want)
		}
	}
	for name, port := range ports {
		hp := "127.0.0.1:" + strconv.Itoa(port)
		base := "http://" + hp
		// The Host header decides the advertised host; HTTP URLs keep its port
		// (published ports), RTSP URLs use the shared RTSP port.
		for _, host := range []string{hp, "sim.example:28001", "[2001:db8::1]:18001"} {
			r := soapCall(t, base+"/onvif/device_service", host, "", `<tds:GetServices><tds:IncludeCapability>false</tds:IncludeCapability></tds:GetServices>`)
			for _, svc := range []string{"device_service", "media_service"} {
				if x := "<tds:XAddr>http://" + host + "/onvif/" + svc + "</tds:XAddr>"; !strings.Contains(r.body, x) {
					t.Errorf("%s: GetServices lacks %s:\n%s", name, x, r.body)
				}
			}
			r = soapCall(t, base+"/onvif/media_service", host, wsseHeader("admin", "pw"), getStreamURI)
			want := "rtsp://" + net.JoinHostPort(hostOnly(host), strconv.Itoa(rtspPort)) + "/" + name + "/stream1"
			if got := element(t, r.body, "tt:Uri"); got != want {
				t.Errorf("%s: stream URI = %q, want %q", name, got, want)
			}
			r = soapCall(t, base+"/onvif/media_service", host, wsseHeader("admin", "pw"), getSnapshotURI)
			if got, want := element(t, r.body, "tt:Uri"), "http://"+host+"/snapshot.jpg"; got != want {
				t.Errorf("%s: snapshot URI = %q, want %q", name, got, want)
			}
		}
		r := httpGet(t, http.MethodGet, base+"/snapshot.jpg", "")
		if r.status != http.StatusUnauthorized {
			t.Errorf("%s: snapshot without credentials: status %d", name, r.status)
		}
		r = httpGet(t, http.MethodGet, base+"/snapshot.jpg", digestGET(r.header.Get("WWW-Authenticate"), "pw", "/snapshot.jpg"))
		if r.status != http.StatusOK || r.header.Get("Content-Type") != "image/jpeg" {
			t.Errorf("%s: snapshot: status %d, type %q", name, r.status, r.header.Get("Content-Type"))
		}
		playOnce(t, "rtsp://admin:pw@127.0.0.1:"+strconv.Itoa(rtspPort)+"/"+name+"/stream1", gortsplib.ProtocolTCP)
		// Path-mode paths are not served.
		if r := httpGet(t, http.MethodGet, base+"/onvif/"+name+"/device_service", ""); r.status != http.StatusNotFound {
			t.Errorf("%s: path-mode path: status %d, want 404", name, r.status)
		}
	}
}

func TestPortStrategyAdvertiseHostAndNoSnapshot(t *testing.T) {
	m, s := newPortTestManager(t, "127.0.0.1", "cams.test")
	cfg := portCam("one", freeTCPPortOn(t, "127.0.0.1"))
	cfg.Source = "nosnap"
	c, err := m.Add(cfg)
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(cfg.ONVIFPort)
	r := soapCall(t, "http://127.0.0.1:"+port+"/onvif/media_service", "other:1", wsseHeader("admin", "pw"), getStreamURI)
	if got, want := element(t, r.body, "tt:Uri"), "rtsp://cams.test:"+strconv.Itoa(s.path.port)+"/one/stream1"; got != want {
		t.Errorf("stream URI = %q, want %q", got, want)
	}
	r = soapCall(t, "http://127.0.0.1:"+port+"/onvif/device_service", "other:1", "", `<tds:GetCapabilities/>`)
	if !strings.Contains(r.body, "http://cams.test:"+port+"/onvif/media_service") {
		t.Errorf("GetCapabilities lacks the advertised host:\n%s", r.body)
	}
	if ep := c.Endpoint(); ep.SnapshotPath != "" {
		t.Errorf("snapshot path = %q, want none", ep.SnapshotPath)
	}
	if r := httpGet(t, http.MethodGet, "http://127.0.0.1:"+port+"/snapshot.jpg", ""); r.status != http.StatusNotFound {
		t.Errorf("snapshot: status %d, want 404", r.status)
	}
}

func TestPortStrategyIPv6(t *testing.T) {
	l, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6: %v", err)
	}
	l.Close()
	port := freeTCPPortOn(t, "::1")
	m, s := newPortTestManager(t, "::1", "")
	if _, err := m.Add(portCam("one", port)); err != nil {
		t.Fatal(err)
	}
	u := url.URL{Scheme: "http", Host: net.JoinHostPort("::1", strconv.Itoa(port)), Path: "/onvif/media_service"}
	r := soapCall(t, u.String(), "", wsseHeader("admin", "pw"), getStreamURI)
	if got, want := element(t, r.body, "tt:Uri"), "rtsp://[::1]:"+strconv.Itoa(s.path.port)+"/one/stream1"; got != want {
		t.Errorf("stream URI = %q, want %q", got, want)
	}
}

// TestPortStrategyPortInUse: a taken port is an error naming the camera and the
// port, and leaves nothing behind.
func TestPortStrategyPortInUse(t *testing.T) {
	m, _ := newPortTestManager(t, "127.0.0.1", "")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_, err = m.Add(portCam("one", port))
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("error = %v, want EADDRINUSE", err)
	}
	for _, want := range []string{`camera "one"`, "ONVIF port " + strconv.Itoa(port) + " is already in use"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	l.Close()
	// The RTSP mount was undone, and add and remove free the port each time.
	for range 3 {
		if _, err := m.Add(portCam("one", port)); err != nil {
			t.Fatal(err)
		}
		if r := httpGet(t, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+"/snapshot.jpg", ""); r.status != http.StatusUnauthorized {
			t.Errorf("snapshot: status %d", r.status)
		}
		if err := m.Remove("one"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Add(authCam("two")); err == nil || !strings.Contains(err.Error(), "no ONVIF port assigned") {
		t.Errorf("camera without a port: error = %v", err)
	}
}

// TestFaultPortMode: offline and ONVIF faults act on the camera's own server
// only, and a request held by a blackhole does not block Remove.
func TestFaultPortMode(t *testing.T) {
	m, _ := newPortTestManager(t, "127.0.0.1", "")
	var cams []*Camera
	var bases []string
	for _, name := range []string{"one", "two"} {
		port := freeTCPPortOn(t, "127.0.0.1")
		c, err := m.Add(portCam(name, port))
		if err != nil {
			t.Fatal(err)
		}
		cams = append(cams, c)
		bases = append(bases, "http://127.0.0.1:"+strconv.Itoa(port))
	}
	inject := func(s fault.Set) {
		t.Helper()
		if err := cams[0].InjectFault(fault.Injection{Set: s}); err != nil {
			t.Fatal(err)
		}
	}
	const date = `<tds:GetSystemDateAndTime/>`
	inject(fault.Set{ONVIFError: &fault.ONVIFError{}})
	if r := soapCall(t, bases[0]+"/onvif/device_service", "", "", date); !strings.Contains(r.body, "Fault>") {
		t.Errorf("onvif_error: no fault:\n%s", r.body)
	}
	if r := soapCall(t, bases[1]+"/onvif/device_service", "", "", date); r.status != http.StatusOK {
		t.Errorf("other camera: status %d", r.status)
	}
	cams[0].ClearFaults()

	inject(fault.Set{Offline: &fault.Offline{}})
	if resp, err := http.Get(bases[0] + "/snapshot.jpg"); err == nil {
		resp.Body.Close()
		t.Errorf("offline camera answered with %d", resp.StatusCode)
	}
	if r := httpGet(t, http.MethodGet, bases[1]+"/snapshot.jpg", ""); r.status != http.StatusUnauthorized {
		t.Errorf("other camera: status %d", r.status)
	}

	inject(fault.Set{Offline: &fault.Offline{Mode: fault.OfflineBlackhole}})
	held := sendRaw(t, strings.TrimPrefix(bases[0], "http://"), "GET /snapshot.jpg HTTP/1.1\r\nHost: x\r\n\r\n")
	time.Sleep(100 * time.Millisecond)
	removed := make(chan error, 1)
	go func() { removed <- m.Remove("one") }()
	select {
	case err := <-removed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(timeout):
		t.Fatal("Remove blocked by a held request")
	}
	if got := <-held; got != "" {
		t.Errorf("held request answered: %q", got)
	}
}

func TestPortOptionsFromConfig(t *testing.T) {
	cfg, err := config.Parse([]byte("version: 1\nnetwork: {mode: port, path: {listen_host: \"::1\", advertise_host: h, rtsp_port: 1554}}\nrtsp: {transports: [tcp]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	o := PortOptionsFromConfig(cfg)
	if o.Address != "[::1]:1554" || o.HTTPHost != "::1" || o.HTTPAddress != "" || o.AdvertiseHost != "h" || o.UDPRTPAddress != "" || o.DisableTCP {
		t.Errorf("options = %+v", o)
	}
}
