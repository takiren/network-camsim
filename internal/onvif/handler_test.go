package onvif_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takiren/network-camsim/internal/onvif"
)

func noAuthServer(t *testing.T) (dsvc, msvc string) {
	t.Helper()
	srv := newServer(t, &testDevice{noAuth: true})
	return srv.URL + "/onvif/device_service", srv.URL + "/onvif/media_service"
}

func TestImplementedActions(t *testing.T) {
	dsvc, msvc := noAuthServer(t)
	tests := []struct {
		url, req, resp string
	}{
		{dsvc, `<tds:GetSystemDateAndTime/>`, "tds:GetSystemDateAndTimeResponse"},
		{dsvc, `<tds:GetCapabilities><tds:Category>All</tds:Category></tds:GetCapabilities>`, "tds:GetCapabilitiesResponse"},
		{dsvc, `<tds:GetServices><tds:IncludeCapability>true</tds:IncludeCapability></tds:GetServices>`, "tds:GetServicesResponse"},
		{dsvc, `<tds:GetServiceCapabilities/>`, "tds:GetServiceCapabilitiesResponse"},
		{dsvc, `<tds:GetDeviceInformation/>`, "tds:GetDeviceInformationResponse"},
		{dsvc, `<tds:GetScopes/>`, "tds:GetScopesResponse"},
		{dsvc, `<tds:GetNetworkInterfaces/>`, "tds:GetNetworkInterfacesResponse"},
		{dsvc, `<tds:GetHostname/>`, "tds:GetHostnameResponse"},
		{dsvc, `<tds:GetDNS/>`, "tds:GetDNSResponse"},
		{dsvc, `<tds:GetNTP/>`, "tds:GetNTPResponse"},
		{msvc, `<trt:GetServiceCapabilities/>`, "trt:GetServiceCapabilitiesResponse"},
		{msvc, `<trt:GetProfiles/>`, "trt:GetProfilesResponse"},
		{msvc, `<trt:GetProfile><trt:ProfileToken>main</trt:ProfileToken></trt:GetProfile>`, "trt:GetProfileResponse"},
		{msvc, `<trt:GetStreamUri><trt:StreamSetup><tt:Stream>RTP-Unicast</tt:Stream><tt:Transport><tt:Protocol>UDP</tt:Protocol></tt:Transport></trt:StreamSetup><trt:ProfileToken>main</trt:ProfileToken></trt:GetStreamUri>`, "trt:GetStreamUriResponse"},
		{msvc, `<trt:GetSnapshotUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetSnapshotUri>`, "trt:GetSnapshotUriResponse"},
		{msvc, `<trt:GetVideoSources/>`, "trt:GetVideoSourcesResponse"},
		{msvc, `<trt:GetVideoSourceConfigurations/>`, "trt:GetVideoSourceConfigurationsResponse"},
		{msvc, `<trt:GetVideoSourceConfiguration><trt:ConfigurationToken>VideoSourceConfig0</trt:ConfigurationToken></trt:GetVideoSourceConfiguration>`, "trt:GetVideoSourceConfigurationResponse"},
		{msvc, `<trt:GetVideoEncoderConfigurations/>`, "trt:GetVideoEncoderConfigurationsResponse"},
		{msvc, `<trt:GetVideoEncoderConfiguration><trt:ConfigurationToken>VideoEncoderConfig0</trt:ConfigurationToken></trt:GetVideoEncoderConfiguration>`, "trt:GetVideoEncoderConfigurationResponse"},
		{msvc, `<trt:GetVideoEncoderConfigurationOptions><trt:ProfileToken>main</trt:ProfileToken></trt:GetVideoEncoderConfigurationOptions>`, "trt:GetVideoEncoderConfigurationOptionsResponse"},
	}
	for _, tt := range tests {
		t.Run(strings.TrimSuffix(tt.resp, "Response"), func(t *testing.T) {
			r := soap12(t, tt.url, "", tt.req)
			if r.status != http.StatusOK {
				t.Fatalf("status = %d, body:\n%s", r.status, r.raw)
			}
			if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/soap+xml") {
				t.Errorf("Content-Type = %q", ct)
			}
			if r.env == nil || r.env.XMLName.Space != nsSOAP12 || r.env.XMLName.Local != "Envelope" {
				t.Fatalf("not a SOAP 1.2 envelope:\n%s", r.raw)
			}
			if r.env.find("s12:Body", tt.resp) == nil {
				t.Errorf("response element %s not found:\n%s", tt.resp, r.raw)
			}
		})
	}
}

func TestDeviceServiceContents(t *testing.T) {
	dsvc, _ := noAuthServer(t)
	host := strings.TrimPrefix(strings.TrimSuffix(dsvc, "/onvif/device_service"), "http://")

	t.Run("GetCapabilities", func(t *testing.T) {
		b := soap12(t, dsvc, "", `<tds:GetCapabilities/>`).body(t)
		if got := b.text("tds:Capabilities", "tt:Device", "tt:XAddr"); got != dsvc {
			t.Errorf("Device XAddr = %q, want %q", got, dsvc)
		}
		if got, want := b.text("tds:Capabilities", "tt:Media", "tt:XAddr"), "http://"+host+"/onvif/media_service"; got != want {
			t.Errorf("Media XAddr = %q, want %q", got, want)
		}
		b = soap12(t, dsvc, "", `<tds:GetCapabilities><tds:Category>Media</tds:Category></tds:GetCapabilities>`).body(t)
		if b.find("tds:Capabilities", "tt:Device") != nil || b.find("tds:Capabilities", "tt:Media") == nil {
			t.Errorf("Category=Media returned wrong capabilities")
		}
	})

	t.Run("GetServices", func(t *testing.T) {
		b := soap12(t, dsvc, "", `<tds:GetServices><tds:IncludeCapability>false</tds:IncludeCapability></tds:GetServices>`).body(t)
		svcs := b.all("tds:Service")
		if len(svcs) != 2 {
			t.Fatalf("got %d services, want 2 (no Media2)", len(svcs))
		}
		if svcs[0].text("tds:Namespace") != nsTDS || svcs[1].text("tds:Namespace") != nsTRT {
			t.Errorf("service namespaces = %q, %q", svcs[0].text("tds:Namespace"), svcs[1].text("tds:Namespace"))
		}
		if svcs[0].find("tds:Capabilities") != nil {
			t.Errorf("capabilities included although IncludeCapability=false")
		}
		b = soap12(t, dsvc, "", `<tds:GetServices><tds:IncludeCapability>true</tds:IncludeCapability></tds:GetServices>`).body(t)
		svcs = b.all("tds:Service")
		if svcs[0].find("tds:Capabilities", "tds:Capabilities", "tds:Security") == nil ||
			svcs[1].find("tds:Capabilities", "trt:Capabilities", "trt:StreamingCapabilities") == nil {
			t.Errorf("capabilities missing:\n%s", b.Text)
		}
	})

	t.Run("GetDeviceInformation", func(t *testing.T) {
		b := soap12(t, dsvc, "", `<tds:GetDeviceInformation/>`).body(t)
		for el, want := range map[string]string{
			"tds:Manufacturer": "CamSim", "tds:Model": "VirtualCam-1", "tds:FirmwareVersion": "0.1.0",
			"tds:SerialNumber": "SN-1", "tds:HardwareId": "HW-1",
		} {
			if got := b.text(el); got != want {
				t.Errorf("%s = %q, want %q", el, got, want)
			}
		}
	})

	t.Run("GetScopes", func(t *testing.T) {
		b := soap12(t, dsvc, "", `<tds:GetScopes/>`).body(t)
		var items []string
		for _, s := range b.all("tds:Scopes") {
			items = append(items, s.text("tt:ScopeItem"))
		}
		joined := strings.Join(items, " ")
		for _, want := range []string{"onvif://www.onvif.org/Profile/Streaming", "onvif://www.onvif.org/name/entrance", "onvif://www.onvif.org/hardware/VirtualCam-1"} {
			if !strings.Contains(joined, want) {
				t.Errorf("scopes %q missing %q", joined, want)
			}
		}
	})

	t.Run("GetHostname", func(t *testing.T) {
		b := soap12(t, dsvc, "", `<tds:GetHostname/>`).body(t)
		if got := b.text("tds:HostnameInformation", "tt:Name"); got != "entrance" {
			t.Errorf("hostname = %q", got)
		}
	})

	t.Run("GetNetworkInterfaces", func(t *testing.T) {
		b := soap12(t, dsvc, "", `<tds:GetNetworkInterfaces/>`).body(t)
		mac := b.text("tds:NetworkInterfaces", "tt:Info", "tt:HwAddress")
		if !regexp.MustCompile(`^[0-9a-f]{2}(:[0-9a-f]{2}){5}$`).MatchString(mac) {
			t.Fatalf("HwAddress = %q", mac)
		}
		var first int
		_, _ = fmt.Sscanf(mac[:2], "%x", &first)
		if first&0x03 != 0x02 {
			t.Errorf("HwAddress %q is not a locally administered unicast address", mac)
		}
		if got := b.text("tds:NetworkInterfaces", "tt:IPv4", "tt:Config", "tt:Manual", "tt:Address"); got != "127.0.0.1" {
			t.Errorf("IPv4 address = %q, want 127.0.0.1", got)
		}
	})

	t.Run("GetSystemDateAndTime", func(t *testing.T) {
		fixed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.FixedZone("JST", 9*3600))
		srv := newServer(t, &testDevice{noAuth: true, nowFunc: func() time.Time { return fixed }})
		b := soap12(t, srv.URL+"/onvif/device_service", "", `<tds:GetSystemDateAndTime/>`).body(t)
		u := b.find("tds:SystemDateAndTime", "tt:UTCDateTime")
		got := fmt.Sprintf("%s-%s-%s %s:%s:%s",
			u.text("tt:Date", "tt:Year"), u.text("tt:Date", "tt:Month"), u.text("tt:Date", "tt:Day"),
			u.text("tt:Time", "tt:Hour"), u.text("tt:Time", "tt:Minute"), u.text("tt:Time", "tt:Second"))
		if got != "2030-1-1 18:4:5" {
			t.Errorf("UTCDateTime = %s, want 2030-1-1 18:4:5", got)
		}
	})
}

func TestMediaServiceContents(t *testing.T) {
	_, msvc := noAuthServer(t)

	t.Run("GetProfiles", func(t *testing.T) {
		b := soap12(t, msvc, "", `<trt:GetProfiles/>`).body(t)
		profiles := b.all("trt:Profiles")
		if len(profiles) != 1 {
			t.Fatalf("got %d profiles, want 1", len(profiles))
		}
		p := profiles[0]
		if p.attr("token") != "main" || p.attr("fixed") != "true" {
			t.Errorf("profile attrs = %v", p.Attrs)
		}
		if got := p.find("tt:VideoSourceConfiguration").text("tt:SourceToken"); got != onvif.VideoSourceToken {
			t.Errorf("SourceToken = %q", got)
		}
		vec := p.find("tt:VideoEncoderConfiguration")
		for _, c := range []struct{ path, want string }{
			{"tt:Encoding", "H264"},
			{"tt:Resolution/tt:Width", "1920"},
			{"tt:Resolution/tt:Height", "1080"},
			{"tt:RateControl/tt:FrameRateLimit", "15"},
			{"tt:RateControl/tt:BitrateLimit", "4096"},
			{"tt:H264/tt:GovLength", "30"},
			{"tt:H264/tt:H264Profile", "High"},
		} {
			if got := vec.text(strings.Split(c.path, "/")...); got != c.want {
				t.Errorf("VideoEncoderConfiguration %s = %q, want %q", c.path, got, c.want)
			}
		}
	})

	t.Run("GetVideoSources", func(t *testing.T) {
		b := soap12(t, msvc, "", `<trt:GetVideoSources/>`).body(t)
		if got := b.text("trt:VideoSources", "tt:Framerate"); got != "15" {
			t.Errorf("Framerate = %q", got)
		}
	})

	t.Run("GetVideoEncoderConfigurationOptions", func(t *testing.T) {
		b := soap12(t, msvc, "", `<trt:GetVideoEncoderConfigurationOptions/>`).body(t)
		if got := b.text("trt:Options", "tt:H264", "tt:H264ProfilesSupported"); got != "High" {
			t.Errorf("H264ProfilesSupported = %q", got)
		}
		if got := b.text("trt:Options", "tt:H264", "tt:GovLengthRange", "tt:Max"); got != "30" {
			t.Errorf("GovLengthRange max = %q", got)
		}
	})

	t.Run("GetStreamUriAnyTransport", func(t *testing.T) {
		for _, proto := range []string{"UDP", "TCP", "RTSP", "HTTP"} {
			b := soap12(t, msvc, "", `<trt:GetStreamUri><trt:StreamSetup><tt:Stream>RTP-Unicast</tt:Stream><tt:Transport><tt:Protocol>`+
				proto+`</tt:Protocol></tt:Transport></trt:StreamSetup><trt:ProfileToken>main</trt:ProfileToken></trt:GetStreamUri>`).body(t)
			if got := b.text("trt:MediaUri", "tt:Uri"); got != "rtsp://127.0.0.1:8554/entrance/stream1" {
				t.Errorf("%s: Uri = %q", proto, got)
			}
		}
	})

	t.Run("NoSnapshot", func(t *testing.T) {
		srv := newServer(t, &testDevice{noAuth: true, noSnapshot: true})
		r := soap12(t, srv.URL+"/onvif/media_service", "", `<trt:GetSnapshotUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetSnapshotUri>`)
		if got := r.faultCodes(t); got != "s:Receiver ter:ActionNotSupported" {
			t.Errorf("fault = %q", got)
		}
		b := soap12(t, srv.URL+"/onvif/media_service", "", `<trt:GetServiceCapabilities/>`).body(t)
		if got := b.find("trt:Capabilities").attr("SnapshotUri"); got != "false" {
			t.Errorf("SnapshotUri capability = %q", got)
		}
	})
}

func TestEscaping(t *testing.T) {
	nasty := `a<b>&"c'` + "\x01"
	srv := newServer(t, &testDevice{noAuth: true, info: &onvif.DeviceInfo{
		Name: nasty, Manufacturer: nasty, Model: nasty, FirmwareVersion: nasty,
		SerialNumber: nasty, HardwareID: nasty, Scopes: []string{nasty}, MACAddress: nasty, IPv4Address: nasty,
	}})
	want := strings.ReplaceAll(nasty, "\x01", "\uFFFD")
	dsvc := srv.URL + "/onvif/device_service"
	for _, tc := range []struct{ req, path string }{
		{`<tds:GetDeviceInformation/>`, "tds:Manufacturer"},
		{`<tds:GetDeviceInformation/>`, "tds:HardwareId"},
		{`<tds:GetHostname/>`, "tds:HostnameInformation/tt:Name"},
		{`<tds:GetNetworkInterfaces/>`, "tds:NetworkInterfaces/tt:Info/tt:HwAddress"},
		{`<tds:GetNetworkInterfaces/>`, "tds:NetworkInterfaces/tt:IPv4/tt:Config/tt:Manual/tt:Address"},
	} {
		r := soap12(t, dsvc, "", tc.req)
		if r.env == nil {
			t.Fatalf("%s: response is not well-formed XML:\n%s", tc.req, r.raw)
		}
		if got := r.body(t).text(strings.Split(tc.path, "/")...); got != want {
			t.Errorf("%s %s = %q, want %q", tc.req, tc.path, got, want)
		}
	}
	b := soap12(t, dsvc, "", `<tds:GetScopes/>`).body(t)
	scopes := b.all("tds:Scopes")
	if got := scopes[len(scopes)-1].text("tt:ScopeItem"); got != want {
		t.Errorf("scope = %q, want %q", got, want)
	}
}

func TestFaults(t *testing.T) {
	dsvc, msvc := noAuthServer(t)
	tests := []struct {
		name, url, req string
		status         int
		codes          string
	}{
		{"UnsupportedDeviceAction", dsvc, `<tds:SystemReboot/>`, 500, "s:Receiver ter:ActionNotSupported"},
		{"SetterIsNotSupported", msvc, `<trt:SetVideoEncoderConfiguration/>`, 500, "s:Receiver ter:ActionNotSupported"},
		{"Media2IsNotServed", msvc, `<tr2:GetProfiles xmlns:tr2="http://www.onvif.org/ver20/media/wsdl"/>`, 500, "s:Receiver ter:ActionNotSupported"},
		{"UnknownProfile", msvc, `<trt:GetProfile><trt:ProfileToken>nope</trt:ProfileToken></trt:GetProfile>`, 400, "s:Sender ter:InvalidArgVal ter:NoProfile"},
		{"StreamUriUnknownProfile", msvc, `<trt:GetStreamUri><trt:ProfileToken>x</trt:ProfileToken></trt:GetStreamUri>`, 400, "s:Sender ter:InvalidArgVal ter:NoProfile"},
		{"Multicast", msvc, `<trt:GetStreamUri><trt:StreamSetup><tt:Stream>RTP-Multicast</tt:Stream></trt:StreamSetup><trt:ProfileToken>main</trt:ProfileToken></trt:GetStreamUri>`, 400, "s:Sender ter:InvalidArgVal ter:InvalidStreamSetup"},
		{"UnknownConfig", msvc, `<trt:GetVideoEncoderConfiguration><trt:ConfigurationToken>x</trt:ConfigurationToken></trt:GetVideoEncoderConfiguration>`, 400, "s:Sender ter:InvalidArgVal ter:NoConfig"},
		{"UnsupportedCategory", dsvc, `<tds:GetCapabilities><tds:Category>PTZ</tds:Category></tds:GetCapabilities>`, 500, "s:Receiver ter:ActionNotSupported ter:NoSuchService"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := soap12(t, tt.url, "", tt.req)
			if r.status != tt.status {
				t.Errorf("status = %d, want %d", r.status, tt.status)
			}
			if got := r.faultCodes(t); got != tt.codes {
				t.Errorf("fault codes = %q, want %q", got, tt.codes)
			}
			if r.env.find("s12:Body", "s12:Fault", "s12:Reason", "s12:Text") == nil {
				t.Errorf("fault has no Reason/Text")
			}
		})
	}
}

func TestNoNamespaceAction(t *testing.T) {
	// path mode: the camera name may contain "media".
	mux := http.NewServeMux()
	mux.Handle("/onvif/media-room/", onvif.NewHandler(&testDevice{noAuth: true}, onvif.Options{}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, tc := range []struct{ path, body, resp string }{
		{"/onvif/media-room/device_service", `<GetServiceCapabilities/>`, "tds:GetServiceCapabilitiesResponse"},
		{"/onvif/media-room/media_service", `<GetServiceCapabilities/>`, "trt:GetServiceCapabilitiesResponse"},
		{"/onvif/media-room/device_service", `<GetDeviceInformation/>`, "tds:GetDeviceInformationResponse"},
	} {
		r := soap12(t, srv.URL+tc.path, "", tc.body)
		if r.status != 200 || r.env.find("s12:Body", tc.resp) == nil {
			t.Errorf("%s %s: status %d\n%s", tc.path, tc.body, r.status, r.raw)
		}
	}
}

func TestMalformedRequests(t *testing.T) {
	dsvc, _ := noAuthServer(t)

	r := post(t, dsvc, "application/soap+xml", `<s:Envelope xmlns:s="`+nsSOAP12+`"><s:Body><tds:GetScopes`, nil)
	if r.status != 400 || r.faultCodes(t) != "s:Sender ter:WellFormed" {
		t.Errorf("truncated XML: status %d, %s", r.status, r.raw)
	}

	r = post(t, dsvc, "application/soap+xml", `<s:Envelope xmlns:s="urn:bogus"><s:Body/></s:Envelope>`, nil)
	if r.status != 500 || r.faultCodes(t) != "s:VersionMismatch" {
		t.Errorf("bogus envelope: status %d, %s", r.status, r.raw)
	}

	r = post(t, dsvc, "application/soap+xml", envelope12("", ""), nil)
	if r.status != 400 || r.faultCodes(t) != "s:Sender ter:WellFormed" {
		t.Errorf("empty body: status %d, %s", r.status, r.raw)
	}

	r = post(t, dsvc, "application/soap+xml", strings.Repeat(" ", 2<<20), nil)
	if r.status != 400 {
		t.Errorf("huge body: status %d", r.status)
	}

	resp, err := http.Get(dsvc)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", resp.StatusCode)
	}
}

func TestSOAP11(t *testing.T) {
	dsvc, _ := noAuthServer(t)

	r := post(t, dsvc, "text/xml; charset=utf-8", envelope11(`<tds:GetDeviceInformation/>`), http.Header{"Soapaction": {`"http://www.onvif.org/ver10/device/wsdl/GetDeviceInformation"`}})
	if r.status != 200 {
		t.Fatalf("status = %d:\n%s", r.status, r.raw)
	}
	if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/xml") {
		t.Errorf("Content-Type = %q", ct)
	}
	if r.env.XMLName.Space != nsSOAP11 || r.env.find("s11:Body", "tds:GetDeviceInformationResponse", "tds:Model") == nil {
		t.Errorf("unexpected SOAP 1.1 response:\n%s", r.raw)
	}

	r = post(t, dsvc, "text/xml", envelope11(`<tds:SystemReboot/>`), nil)
	if r.status != 500 {
		t.Errorf("fault status = %d, want 500", r.status)
	}
	if got := r.env.text("s11:Body", "s11:Fault"); got == "<missing>" {
		t.Fatalf("no SOAP 1.1 fault:\n%s", r.raw)
	}
	if !strings.Contains(r.raw, "<faultcode>s:Server</faultcode>") {
		t.Errorf("unexpected faultcode:\n%s", r.raw)
	}
}

func TestHooks(t *testing.T) {
	cred := onvif.Credentials{Username: "admin", Password: "pw"}

	t.Run("InjectedFault", func(t *testing.T) {
		var (
			mu   sync.Mutex
			seen []onvif.Action
		)
		srv := newServerOpts(t, &testDevice{noAuth: true}, onvif.Options{Hooks: onvif.Hooks{
			Intercept: func(_ context.Context, a onvif.Action) onvif.Injection {
				mu.Lock()
				seen = append(seen, a)
				mu.Unlock()
				if a == (onvif.Action{Service: onvif.ServiceMedia, Name: "GetStreamUri"}) {
					return onvif.Injection{Fault: onvif.ErrActionFailed("injected")}
				}
				return onvif.Injection{}
			},
		}})
		msvc := srv.URL + "/onvif/media_service"
		if r := soap12(t, msvc, "", `<trt:GetProfiles/>`); r.status != 200 {
			t.Errorf("GetProfiles status = %d", r.status)
		}
		r := soap12(t, msvc, "", `<trt:GetStreamUri><trt:ProfileToken>main</trt:ProfileToken></trt:GetStreamUri>`)
		if r.status != 500 || r.faultCodes(t) != "s:Receiver ter:Action" || !strings.Contains(r.raw, "injected") {
			t.Errorf("injected fault: status %d\n%s", r.status, r.raw)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 || seen[0].Name != "GetProfiles" || seen[0].Service != onvif.ServiceMedia {
			t.Errorf("Intercept saw %v", seen)
		}
	})

	t.Run("Delay", func(t *testing.T) {
		srv := newServerOpts(t, &testDevice{noAuth: true}, onvif.Options{Hooks: onvif.Hooks{
			Intercept: func(context.Context, onvif.Action) onvif.Injection {
				return onvif.Injection{Delay: 100 * time.Millisecond}
			},
		}})
		start := time.Now()
		if r := soap12(t, srv.URL+"/onvif/device_service", "", `<tds:GetScopes/>`); r.status != 200 {
			t.Errorf("status = %d", r.status)
		}
		if d := time.Since(start); d < 100*time.Millisecond {
			t.Errorf("response after %v, want >= 100ms", d)
		}
	})

	t.Run("DelayCanceled", func(t *testing.T) {
		h := onvif.NewHandler(&testDevice{noAuth: true}, onvif.Options{Hooks: onvif.Hooks{
			Intercept: func(context.Context, onvif.Action) onvif.Injection {
				return onvif.Injection{Delay: time.Hour}
			},
		}})
		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/onvif/device_service", strings.NewReader(envelope12("", `<tds:GetScopes/>`)))
		done := make(chan struct{})
		go func() {
			h.ServeHTTP(httptest.NewRecorder(), req)
			close(done)
		}()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("handler did not return after the request was canceled")
		}
	})

	t.Run("FailAuth", func(t *testing.T) {
		for _, dev := range []*testDevice{{cred: cred}, {noAuth: true}} {
			srv := newServerOpts(t, dev, onvif.Options{Hooks: onvif.Hooks{
				Intercept: func(context.Context, onvif.Action) onvif.Injection { return onvif.Injection{FailAuth: true} },
			}})
			msvc, dsvc := srv.URL+"/onvif/media_service", srv.URL+"/onvif/device_service"
			r := soap12(t, msvc, wsse("admin", "pw", true, time.Now(), nil), `<trt:GetProfiles/>`)
			if r.status != 400 || r.faultCodes(t) != "s:Sender ter:NotAuthorized" {
				t.Errorf("noAuth=%v, correct WSSE: status %d\n%s", dev.noAuth, r.status, r.raw)
			}
			r = soap12(t, msvc, "", `<trt:GetProfiles/>`)
			if r.status != 401 || r.header.Get("WWW-Authenticate") == "" {
				t.Errorf("noAuth=%v, no credentials: status %d", dev.noAuth, r.status)
			}
			if r := soap12(t, dsvc, "", `<tds:GetSystemDateAndTime/>`); r.status != 200 {
				t.Errorf("noAuth=%v, PRE_AUTH action: status %d", dev.noAuth, r.status)
			}
		}
	})

	t.Run("ClockOffset", func(t *testing.T) {
		base := time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)
		srv := newServerOpts(t, &testDevice{cred: cred, nowFunc: func() time.Time { return base }}, onvif.Options{Hooks: onvif.Hooks{
			ClockOffset: func() time.Duration { return time.Hour },
		}})
		dsvc := srv.URL + "/onvif/device_service"
		b := soap12(t, dsvc, "", `<tds:GetSystemDateAndTime/>`).body(t)
		if got := b.text("tds:SystemDateAndTime", "tt:UTCDateTime", "tt:Time", "tt:Hour"); got != "13" {
			t.Errorf("hour = %s, want 13", got)
		}
		if r := soap12(t, dsvc, wsse("admin", "pw", true, base, nil), `<tds:GetScopes/>`); r.status != 400 {
			t.Errorf("token created by unsynchronized client: status %d, want 400", r.status)
		}
		if r := soap12(t, dsvc, wsse("admin", "pw", true, base.Add(time.Hour), nil), `<tds:GetScopes/>`); r.status != 200 {
			t.Errorf("token created by synchronized client: status %d, want 200\n%s", r.status, r.raw)
		}
	})
}
