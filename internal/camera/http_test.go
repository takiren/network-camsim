package camera

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"html"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"

	"github.com/takiren/network-camsim/internal/config"
)

const (
	snapshotFixture = "../media/testdata/160x120_15fps_gop15.jpg"
	noSnapFixture   = "../media/testdata/160x120_slices4.h264"
)

// newHTTPTestManager returns a manager whose path strategy also serves
// ONVIF/HTTP on a random port. Source "a" has a snapshot, "nosnap" has none.
func newHTTPTestManager(t *testing.T, advertise string) (*Manager, *PathStrategy) {
	t.Helper()
	specs, err := LoadSources(map[string]config.Source{
		"a": {File: fixture, FPS: 15, Snapshot: snapshotFixture},
		// The default snapshot path of this fixture does not exist.
		"nosnap": {File: noSnapFixture, FPS: 15, Snapshot: config.DefaultSnapshotPath(noSnapFixture)},
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := NewPathStrategy(PathOptions{
		Address:       "127.0.0.1:0",
		HTTPAddress:   "127.0.0.1:0",
		AdvertiseHost: advertise,
		Logger:        quiet(),
	})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(specs, ps, WithLogger(quiet()))
	t.Cleanup(m.Close)
	return m, ps
}

func authCam(name, source string) config.ResolvedCamera {
	c := cam(name, source)
	c.Auth = config.Auth{Enabled: true, User: "admin", Password: "pw"}
	c.Device = config.Device{Manufacturer: "Acme", Model: "M1", Firmware: "1.2", Serial: "SN", HardwareID: "HW"}
	return c
}

// wsseHeader builds a WS-Security UsernameToken with PasswordDigest.
func wsseHeader(user, pass string) string {
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	created := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	h := sha1.New()
	h.Write(nonce)
	h.Write([]byte(created))
	h.Write([]byte(pass))
	return `<Security xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"><UsernameToken>` +
		`<Username>` + user + `</Username>` +
		`<Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">` +
		base64.StdEncoding.EncodeToString(h.Sum(nil)) + `</Password>` +
		`<Nonce>` + base64.StdEncoding.EncodeToString(nonce) + `</Nonce>` +
		`<Created xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">` + created + `</Created>` +
		`</UsernameToken></Security>`
}

type httpResult struct {
	status int
	header http.Header
	body   string
}

// soapCall posts a SOAP 1.2 request. host, if not empty, overrides the
// Host header.
func soapCall(t *testing.T, url, host, header, body string) httpResult {
	t.Helper()
	env := `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"` +
		` xmlns:tds="http://www.onvif.org/ver10/device/wsdl" xmlns:trt="http://www.onvif.org/ver10/media/wsdl">` +
		`<s:Header>` + header + `</s:Header><s:Body>` + body + `</s:Body></s:Envelope>`
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(env))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/soap+xml; charset=utf-8")
	if host != "" {
		req.Host = host
	}
	return do(t, req)
}

func do(t *testing.T, req *http.Request) httpResult {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return httpResult{status: resp.StatusCode, header: resp.Header, body: string(b)}
}

func httpGet(t *testing.T, method, url, authz string) httpResult {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	return do(t, req)
}

// element returns the text of the first <prefix:name> element of an XML
// document, unescaped.
func element(t *testing.T, doc, name string) string {
	t.Helper()
	m := regexp.MustCompile(`<` + regexp.QuoteMeta(name) + `>([^<]*)</`).FindStringSubmatch(doc)
	if m == nil {
		t.Fatalf("no <%s> in:\n%s", name, doc)
	}
	return html.UnescapeString(m[1])
}

// digestGET computes an HTTP Digest Authorization for a GET of uri.
func digestGET(challenge, user, pass, uri string) string {
	params := map[string]string{}
	for _, m := range regexp.MustCompile(`(\w+)="([^"]*)"`).FindAllStringSubmatch(challenge, -1) {
		params[m[1]] = m[2]
	}
	h := func(s string) string { x := md5.Sum([]byte(s)); return hex.EncodeToString(x[:]) }
	ha1 := h(user + ":" + params["realm"] + ":" + pass)
	ha2 := h("GET:" + uri)
	const nc, cnonce = "00000001", "abcdef01"
	resp := h(strings.Join([]string{ha1, params["nonce"], nc, cnonce, "auth", ha2}, ":"))
	return `Digest username="` + user + `", realm="` + params["realm"] + `", nonce="` + params["nonce"] +
		`", uri="` + uri + `", qop=auth, nc=` + nc + `, cnonce="` + cnonce + `", response="` + resp + `", algorithm=MD5`
}

// TestONVIFStreamURIToRTP is the M4 integration test: the RTSP URL obtained
// with ONVIF GetStreamUri is played and RTP is received.
func TestONVIFStreamURIToRTP(t *testing.T) {
	m, ps := newHTTPTestManager(t, "")
	c, err := m.Add(authCam("entrance", "a"))
	if err != nil {
		t.Fatal(err)
	}
	httpBase := "http://" + ps.HTTPAddr().String()
	ep := c.Endpoint()
	if ep.HTTPPort != ps.HTTPAddr().(*net.TCPAddr).Port || ep.ONVIFPath != "/onvif/entrance" || ep.SnapshotPath != "/entrance/snapshot.jpg" {
		t.Errorf("endpoint = %+v", ep)
	}

	// GetCapabilities is PRE_AUTH; its XAddrs come from the Host header.
	r := soapCall(t, httpBase+"/onvif/entrance/device_service", "", "", `<tds:GetCapabilities/>`)
	if r.status != http.StatusOK {
		t.Fatalf("GetCapabilities: status %d\n%s", r.status, r.body)
	}
	mediaXAddr := httpBase + "/onvif/entrance/media_service"
	if got := regexp.MustCompile(`<tt:XAddr>[^<]*media_service</tt:XAddr>`).FindString(r.body); !strings.Contains(got, mediaXAddr) {
		t.Errorf("media XAddr = %q, want %q", got, mediaXAddr)
	}

	// GetDeviceInformation reflects the resolved device settings.
	r = soapCall(t, httpBase+"/onvif/entrance/device_service", "", wsseHeader("admin", "pw"), `<tds:GetDeviceInformation/>`)
	if r.status != http.StatusOK || element(t, r.body, "tds:Manufacturer") != "Acme" || element(t, r.body, "tds:SerialNumber") != "SN" {
		t.Errorf("GetDeviceInformation: status %d\n%s", r.status, r.body)
	}

	// GetStreamUri requires the camera's credentials.
	const streamReq = `<trt:GetStreamUri><trt:StreamSetup><Stream xmlns="http://www.onvif.org/ver10/schema">RTP-Unicast</Stream>` +
		`<Transport xmlns="http://www.onvif.org/ver10/schema"><Protocol>RTSP</Protocol></Transport></trt:StreamSetup>` +
		`<trt:ProfileToken>main</trt:ProfileToken></trt:GetStreamUri>`
	if r := soapCall(t, mediaXAddr, "", wsseHeader("admin", "wrong"), streamReq); r.status == http.StatusOK {
		t.Fatal("GetStreamUri accepted a wrong password")
	}
	if r := soapCall(t, mediaXAddr, "", wsseHeader("nobody", "pw"), streamReq); r.status == http.StatusOK {
		t.Fatal("GetStreamUri accepted a wrong user")
	}
	r = soapCall(t, mediaXAddr, "", wsseHeader("admin", "pw"), streamReq)
	if r.status != http.StatusOK {
		t.Fatalf("GetStreamUri: status %d\n%s", r.status, r.body)
	}
	uri := element(t, r.body, "tt:Uri")
	if want := "rtsp://127.0.0.1:" + portOf(ps) + "/entrance/stream1"; uri != want {
		t.Fatalf("stream URI = %q, want %q", uri, want)
	}

	// Play it with the same credentials.
	u, err := base.ParseURL(strings.Replace(uri, "rtsp://", "rtsp://admin:pw@", 1))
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
}

func TestONVIFAdvertisedURLs(t *testing.T) {
	t.Run("HostHeader", func(t *testing.T) {
		m, ps := newHTTPTestManager(t, "")
		if _, err := m.Add(cam("gate", "a")); err != nil {
			t.Fatal(err)
		}
		url := "http://" + ps.HTTPAddr().String() + "/onvif/gate/media_service"
		// A client behind a port mapping: the HTTP port is kept, the RTSP
		// port is the configured one.
		const host = "cams.example:18080"
		checkURLs(t, url, host,
			"http://cams.example:18080/onvif/gate/media_service",
			"rtsp://cams.example:"+portOf(ps)+"/gate/stream1",
			"http://cams.example:18080/gate/snapshot.jpg")
		checkURLs(t, url, "[::1]:8080",
			"http://[::1]:8080/onvif/gate/media_service",
			"rtsp://[::1]:"+portOf(ps)+"/gate/stream1",
			"http://[::1]:8080/gate/snapshot.jpg")
		// Unusable Host values fall back to the local address.
		local := ps.HTTPAddr().String()
		for _, bad := range []string{":1234", "a:b:c"} {
			checkURLs(t, url, bad,
				"http://"+local+"/onvif/gate/media_service",
				"rtsp://127.0.0.1:"+portOf(ps)+"/gate/stream1",
				"http://"+local+"/gate/snapshot.jpg")
		}
	})
	t.Run("AdvertiseHost", func(t *testing.T) {
		m, ps := newHTTPTestManager(t, "cams.test")
		if _, err := m.Add(cam("gate", "a")); err != nil {
			t.Fatal(err)
		}
		hp := strconv.Itoa(ps.HTTPAddr().(*net.TCPAddr).Port)
		url := "http://" + ps.HTTPAddr().String() + "/onvif/gate/media_service"
		// advertise_host wins over the Host header, with the real ports.
		checkURLs(t, url, "other.example:18080",
			"http://cams.test:"+hp+"/onvif/gate/media_service",
			"rtsp://cams.test:"+portOf(ps)+"/gate/stream1",
			"http://cams.test:"+hp+"/gate/snapshot.jpg")
	})
}

// checkURLs checks the media XAddr, stream URI and snapshot URI returned to
// a request with the given Host header.
func checkURLs(t *testing.T, mediaURL, host, wantXAddr, wantStream, wantSnap string) {
	t.Helper()
	r := soapCall(t, mediaURL, host, "", `<tds:GetServices><tds:IncludeCapability>false</tds:IncludeCapability></tds:GetServices>`)
	if !strings.Contains(r.body, "<tds:XAddr>"+wantXAddr+"</tds:XAddr>") {
		t.Errorf("Host %s: GetServices lacks XAddr %s:\n%s", host, wantXAddr, r.body)
	}
	r = soapCall(t, mediaURL, host, "", `<trt:GetStreamUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetStreamUri>`)
	if got := element(t, r.body, "tt:Uri"); got != wantStream {
		t.Errorf("Host %s: stream URI = %q, want %q", host, got, wantStream)
	}
	r = soapCall(t, mediaURL, host, "", `<trt:GetSnapshotUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetSnapshotUri>`)
	if got := element(t, r.body, "tt:Uri"); got != wantSnap {
		t.Errorf("Host %s: snapshot URI = %q, want %q", host, got, wantSnap)
	}
}

func TestSnapshot(t *testing.T) {
	m, ps := newHTTPTestManager(t, "")
	if _, err := m.Add(authCam("entrance", "a")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(cam("open", "a")); err != nil {
		t.Fatal(err)
	}
	c, err := m.Add(cam("blind", "nosnap"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(snapshotFixture)
	if err != nil {
		t.Fatal(err)
	}
	httpBase := "http://" + ps.HTTPAddr().String()

	// Digest authentication with the camera's credentials.
	r := httpGet(t, http.MethodGet, httpBase+"/entrance/snapshot.jpg", "")
	challenge := r.header.Get("WWW-Authenticate")
	if r.status != http.StatusUnauthorized || !strings.HasPrefix(challenge, "Digest ") {
		t.Fatalf("no credentials: status %d, challenge %q", r.status, challenge)
	}
	if r := httpGet(t, http.MethodGet, httpBase+"/entrance/snapshot.jpg", digestGET(challenge, "admin", "wrong", "/entrance/snapshot.jpg")); r.status != http.StatusUnauthorized {
		t.Errorf("wrong password: status %d", r.status)
	}
	r = httpGet(t, http.MethodGet, httpBase+"/entrance/snapshot.jpg", digestGET(challenge, "admin", "pw", "/entrance/snapshot.jpg"))
	if r.status != http.StatusOK || r.header.Get("Content-Type") != "image/jpeg" || r.body != string(want) {
		t.Errorf("snapshot: status %d, type %q, %d bytes", r.status, r.header.Get("Content-Type"), len(r.body))
	}

	// auth: none.
	r = httpGet(t, http.MethodGet, httpBase+"/open/snapshot.jpg", "")
	if r.status != http.StatusOK || !bytes.Equal([]byte(r.body), want) {
		t.Errorf("open snapshot: status %d, %d bytes", r.status, len(r.body))
	}
	// An unauthenticated HEAD of a protected snapshot gets the challenge.
	r = httpGet(t, http.MethodHead, httpBase+"/entrance/snapshot.jpg", "")
	if r.status != http.StatusUnauthorized || !strings.HasPrefix(r.header.Get("WWW-Authenticate"), "Digest ") || r.body != "" {
		t.Errorf("unauthenticated HEAD: status %d, challenge %q", r.status, r.header.Get("WWW-Authenticate"))
	}
	r = httpGet(t, http.MethodHead, httpBase+"/open/snapshot.jpg", "")
	if r.status != http.StatusOK || r.header.Get("Content-Length") != strconv.Itoa(len(want)) || r.body != "" {
		t.Errorf("HEAD: status %d, length %q", r.status, r.header.Get("Content-Length"))
	}
	if r := httpGet(t, http.MethodDelete, httpBase+"/open/snapshot.jpg", ""); r.status != http.StatusMethodNotAllowed {
		t.Errorf("DELETE: status %d", r.status)
	}

	// A camera without snapshot file: no snapshot path, no GetSnapshotUri.
	if p := c.Endpoint().SnapshotPath; p != "" {
		t.Errorf("SnapshotPath = %q for a camera without snapshot", p)
	}
	if r := httpGet(t, http.MethodGet, httpBase+"/blind/snapshot.jpg", ""); r.status != http.StatusNotFound {
		t.Errorf("blind snapshot: status %d", r.status)
	}
	r = soapCall(t, httpBase+"/onvif/blind/media_service", "", "", `<trt:GetSnapshotUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetSnapshotUri>`)
	if !strings.Contains(r.body, "ActionNotSupported") {
		t.Errorf("GetSnapshotUri without snapshot: status %d\n%s", r.status, r.body)
	}
}

func TestHTTPRouting(t *testing.T) {
	m, ps := newHTTPTestManager(t, "")
	if _, err := m.Add(cam("open", "a")); err != nil {
		t.Fatal(err)
	}
	httpBase := "http://" + ps.HTTPAddr().String()
	for _, p := range []string{
		"/", "/onvif/device_service", "/onvif/open", "/onvif/open/", "/onvif/open/ptz_service",
		"/onvif/open/device_service/x", "/onvif/nope/device_service", "/nope/snapshot.jpg",
		"/open/stream1", "/open/snapshot.png", "/snapshot.jpg",
	} {
		if r := httpGet(t, http.MethodGet, httpBase+p, ""); r.status != http.StatusNotFound {
			t.Errorf("GET %s: status %d, want 404", p, r.status)
		}
	}
	if r := soapCall(t, httpBase+"/onvif/open/device_service", "", "", `<tds:GetSystemDateAndTime/>`); r.status != http.StatusOK {
		t.Errorf("GetSystemDateAndTime: status %d", r.status)
	}

	// Removing the camera removes its HTTP services; the name can be
	// reused right away.
	if err := m.Remove("open"); err != nil {
		t.Fatal(err)
	}
	if r := soapCall(t, httpBase+"/onvif/open/device_service", "", "", `<tds:GetSystemDateAndTime/>`); r.status != http.StatusNotFound {
		t.Errorf("after Remove: status %d, want 404", r.status)
	}
	if r := httpGet(t, http.MethodGet, httpBase+"/open/snapshot.jpg", ""); r.status != http.StatusNotFound {
		t.Errorf("snapshot after Remove: status %d, want 404", r.status)
	}
	if _, err := m.Add(cam("open", "a")); err != nil {
		t.Fatal(err)
	}
	if r := httpGet(t, http.MethodGet, httpBase+"/open/snapshot.jpg", ""); r.status != http.StatusOK {
		t.Errorf("snapshot after re-Add: status %d", r.status)
	}
}

// TestHTTPConcurrentAddRemove sends requests to a camera while it is being
// added and removed (run with -race). Every answer must be a clean 200 or
// 404.
func TestHTTPConcurrentAddRemove(t *testing.T) {
	m, ps := newHTTPTestManager(t, "")
	httpBase := "http://" + ps.HTTPAddr().String()
	const env = `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body>` +
		`<GetStreamUri xmlns="http://www.onvif.org/ver10/media/wsdl"><ProfileToken>main</ProfileToken></GetStreamUri>` +
		`</s:Body></s:Envelope>`

	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer func() {
		close(stop)
		wg.Wait()
	}()
	for i := range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				var (
					resp *http.Response
					err  error
				)
				if i%2 == 0 {
					resp, err = http.Get(httpBase + "/flappy/snapshot.jpg")
				} else {
					resp, err = http.Post(httpBase+"/onvif/flappy/media_service", "application/soap+xml", strings.NewReader(env))
				}
				if err != nil {
					t.Errorf("request: %v", err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
					t.Errorf("status %d, want 200 or 404", resp.StatusCode)
					return
				}
			}
		})
	}
	for range 50 {
		if _, err := m.Add(cam("flappy", "a")); err != nil {
			t.Fatal(err)
		}
		if err := m.Remove("flappy"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHTTPDisabled(t *testing.T) {
	m, ps := newTestManager(t) // no HTTPAddress
	c, err := m.Add(cam("x", "a"))
	if err != nil {
		t.Fatal(err)
	}
	if ps.HTTPAddr() != nil {
		t.Error("HTTPAddr is set without HTTPAddress")
	}
	if ep := c.Endpoint(); ep.HTTPPort != 0 || ep.ONVIFPath != "" || ep.SnapshotPath != "" {
		t.Errorf("endpoint = %+v", ep)
	}
}

func TestEndpointHTTPURL(t *testing.T) {
	for _, tc := range []struct {
		ep   Endpoint
		host string
		want string
	}{
		{Endpoint{HTTPPort: 8080}, "192.0.2.1:9999", "http://192.0.2.1:9999/p"},
		{Endpoint{HTTPPort: 8080}, "cams", "http://cams/p"},
		{Endpoint{Host: "cams.test", HTTPPort: 8080}, "ignored:1", "http://cams.test:8080/p"},
		{Endpoint{Host: "172.30.1.5", HTTPPort: 80}, "ignored", "http://172.30.1.5/p"},
		{Endpoint{Host: "fd00::5", HTTPPort: 80}, "ignored", "http://[fd00::5]/p"},
		{Endpoint{Host: "fd00::5", HTTPPort: 8080}, "ignored", "http://[fd00::5]:8080/p"},
	} {
		if got := tc.ep.HTTPURL(tc.host, "/p"); got != tc.want {
			t.Errorf("%+v.HTTPURL(%q) = %q, want %q", tc.ep, tc.host, got, tc.want)
		}
	}
	for in, want := range map[string]string{
		"h": "h", "h:1": "h", "[::1]:1": "::1", "[::1]": "::1", "192.0.2.1": "192.0.2.1",
	} {
		if got := hostOnly(in); got != want {
			t.Errorf("hostOnly(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPathCameraName(t *testing.T) {
	for p, want := range map[string]string{
		"/onvif/gate-01/device_service": "gate-01",
		"/onvif/gate-01/anything":       "gate-01",
		"/gate-01/snapshot.jpg":         "gate-01",
		"/onvif/snapshot.jpg":           "onvif", // camera "onvif"
		"/onvif//device_service":        "",
		"//snapshot.jpg":                "",
		"/onvif/device_service":         "",
		"/a/b/c/d":                      "",
	} {
		got, ok := pathCameraName(p)
		if got != want || ok != (want != "") {
			t.Errorf("pathCameraName(%q) = %q, %v; want %q", p, got, ok, want)
		}
	}
}

func TestPathOptionsHTTPFromConfig(t *testing.T) {
	cfg, err := config.Parse([]byte("version: 1\nnetwork:\n  path:\n    listen_host: 127.0.0.1\n    onvif_port: 9080\nonvif:\n  auth_time_tolerance: 30s\n"))
	if err != nil {
		t.Fatal(err)
	}
	o := PathOptionsFromConfig(cfg)
	if o.HTTPAddress != "127.0.0.1:9080" || o.HTTP.AuthTimeTolerance != 30*time.Second {
		t.Errorf("options = %+v", o)
	}
	// 0 means "no skew accepted", not the onvif package default.
	cfg.ONVIF.AuthTimeTolerance = 0
	if o := PathOptionsFromConfig(cfg); o.HTTP.AuthTimeTolerance <= 0 || o.HTTP.AuthTimeTolerance >= time.Millisecond {
		t.Errorf("tolerance 0: options = %+v", o)
	}
}

func TestLoadSnapshot(t *testing.T) {
	if b, err := loadSnapshot("", true); b != nil || err != nil {
		t.Errorf("empty path: %v, %v", b, err)
	}
	missing := filepath.Join(t.TempDir(), "missing.jpg")
	if b, err := loadSnapshot(missing, false); b != nil || err != nil {
		t.Errorf("missing optional file: %v, %v", b, err)
	}
	if _, err := loadSnapshot(missing, true); err == nil {
		t.Error("missing required file accepted")
	}
	notJPEG := filepath.Join(t.TempDir(), "x.jpg")
	if err := os.WriteFile(notJPEG, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSnapshot(notJPEG, false); err == nil {
		t.Error("non-JPEG accepted")
	}
	if _, err := loadSnapshot(t.TempDir(), false); err == nil {
		t.Error("directory accepted")
	}
	if b, err := loadSnapshot(snapshotFixture, true); err != nil || len(b) == 0 {
		t.Errorf("fixture: %d bytes, %v", len(b), err)
	}
	if _, err := LoadSources(map[string]config.Source{"x": {File: fixture, FPS: 15, Snapshot: notJPEG}}); err == nil || !strings.Contains(err.Error(), `source "x"`) {
		t.Errorf("LoadSources with a bad snapshot: %v", err)
	}
	// An explicitly set snapshot must exist; the default one need not.
	if _, err := LoadSources(map[string]config.Source{"x": {File: fixture, FPS: 15, Snapshot: missing}}); err == nil || !strings.Contains(err.Error(), `source "x"`) {
		t.Errorf("LoadSources with a missing explicit snapshot: %v", err)
	}
	specs, err := LoadSources(map[string]config.Source{"x": {File: noSnapFixture, FPS: 15, Snapshot: config.DefaultSnapshotPath(noSnapFixture)}})
	if err != nil || specs["x"].Snapshot != nil {
		t.Errorf("LoadSources with a missing default snapshot: %v", err)
	}
}
