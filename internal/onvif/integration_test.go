package onvif_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	goonvif "github.com/use-go/onvif"
	"github.com/use-go/onvif/device"
	"github.com/use-go/onvif/media"
	sdkdevice "github.com/use-go/onvif/sdk/device"
	sdkmedia "github.com/use-go/onvif/sdk/media"
	xsdonvif "github.com/use-go/onvif/xsd/onvif"

	"github.com/takiren/network-camsim/internal/onvif"
)

// testDevice is a minimal onvif.Device for tests.
type testDevice struct {
	mu         sync.Mutex
	cred       onvif.Credentials
	noAuth     bool
	noSnapshot bool
	info       *onvif.DeviceInfo
	nowFunc    func() time.Time
}

func (d *testDevice) Info() onvif.DeviceInfo {
	if d.info != nil {
		return *d.info
	}
	return onvif.DeviceInfo{
		Name: "entrance", Manufacturer: "CamSim", Model: "VirtualCam-1",
		FirmwareVersion: "0.1.0", SerialNumber: "SN-1", HardwareID: "HW-1",
	}
}

func (d *testDevice) Credentials() (onvif.Credentials, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cred, !d.noAuth
}

func (d *testDevice) Video() onvif.VideoInfo {
	return onvif.VideoInfo{Width: 1920, Height: 1080, FPS: 15, GOPLength: 30, H264Profile: "High"}
}

func (d *testDevice) ServiceURL(host string, svc onvif.Service) string {
	return "http://" + host + "/onvif/" + string(svc) + "_service"
}

func (d *testDevice) StreamURI(host string) string {
	h := host
	if i := strings.LastIndexByte(h, ':'); i >= 0 {
		h = h[:i]
	}
	return "rtsp://" + h + ":8554/entrance/stream1"
}

func (d *testDevice) SnapshotURI(host string) string {
	if d.noSnapshot {
		return ""
	}
	return "http://" + host + "/snapshot/entrance.jpg"
}

func (d *testDevice) Now() time.Time {
	if d.nowFunc != nil {
		return d.nowFunc()
	}
	return time.Now()
}

func newServer(t *testing.T, dev onvif.Device) *httptest.Server {
	t.Helper()
	return newServerOpts(t, dev, onvif.Options{})
}

func newServerOpts(t *testing.T, dev onvif.Device, opts onvif.Options) *httptest.Server {
	t.Helper()
	h := onvif.NewHandler(dev, opts)
	mux := http.NewServeMux()
	mux.Handle("/onvif/device_service", h)
	mux.Handle("/onvif/media_service", h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestUseGoOnvifClient runs the typical client sequence
// GetCapabilities -> GetProfiles -> GetStreamUri with github.com/use-go/onvif,
// which authenticates with a WS-Security UsernameToken (PasswordDigest).
func TestUseGoOnvifClient(t *testing.T) {
	dev := &testDevice{cred: onvif.Credentials{Username: "admin", Password: "s3cret"}}
	srv := newServer(t, dev)
	host := strings.TrimPrefix(srv.URL, "http://")
	ctx := context.Background()

	// NewDevice calls GetCapabilities and records the service XAddrs.
	cam, err := goonvif.NewDevice(goonvif.DeviceParams{Xaddr: host, Username: "admin", Password: "s3cret"})
	if err != nil {
		t.Fatalf("NewDevice: %v", err)
	}
	if got, want := cam.GetEndpoint("media"), srv.URL+"/onvif/media_service"; got != want {
		t.Errorf("media endpoint = %q, want %q", got, want)
	}

	dt, err := sdkdevice.Call_GetSystemDateAndTime(ctx, cam, device.GetSystemDateAndTime{})
	if err != nil {
		t.Fatalf("GetSystemDateAndTime: %v", err)
	}
	if dt.SystemDateAndTime.DateTimeType != "Manual" {
		t.Errorf("GetSystemDateAndTime DateTimeType = %q", dt.SystemDateAndTime.DateTimeType)
	}

	info, err := sdkdevice.Call_GetDeviceInformation(ctx, cam, device.GetDeviceInformation{})
	if err != nil {
		t.Fatalf("GetDeviceInformation: %v", err)
	}
	if info.Manufacturer != "CamSim" || info.Model != "VirtualCam-1" || info.SerialNumber != "SN-1" {
		t.Errorf("GetDeviceInformation = %+v", info)
	}

	profiles, err := sdkmedia.Call_GetProfiles(ctx, cam, media.GetProfiles{})
	if err != nil {
		t.Fatalf("GetProfiles: %v", err)
	}
	if len(profiles.Profiles) != 1 {
		t.Fatalf("GetProfiles returned %d profiles, want 1", len(profiles.Profiles))
	}
	p := profiles.Profiles[0]
	if p.Token != "main" {
		t.Errorf("profile token = %q, want main", p.Token)
	}
	// use-go/onvif tags its schema types as `xml:"onvif:Name"`, which
	// encoding/xml cannot match against namespaced elements, so only
	// attributes are decoded. The element contents are checked by the unit
	// tests of this package with a namespace aware decoder.
	if got := p.VideoEncoderConfiguration.Token; got != onvif.VideoEncoderConfigToken {
		t.Errorf("VideoEncoderConfiguration token = %q", got)
	}

	uri, err := sdkmedia.Call_GetStreamUri(ctx, cam, media.GetStreamUri{
		ProfileToken: p.Token,
		StreamSetup: xsdonvif.StreamSetup{
			Stream:    "RTP-Unicast",
			Transport: xsdonvif.Transport{Protocol: "RTSP"},
		},
	})
	if err != nil {
		t.Fatalf("GetStreamUri: %v", err)
	}
	if got, want := string(uri.MediaUri.Uri), "rtsp://127.0.0.1:8554/entrance/stream1"; got != want {
		t.Errorf("GetStreamUri = %q, want %q", got, want)
	}

	snap, err := sdkmedia.Call_GetSnapshotUri(ctx, cam, media.GetSnapshotUri{ProfileToken: p.Token})
	if err != nil {
		t.Fatalf("GetSnapshotUri: %v", err)
	}
	if got, want := string(snap.MediaUri.Uri), srv.URL+"/snapshot/entrance.jpg"; got != want {
		t.Errorf("GetSnapshotUri = %q, want %q", got, want)
	}
}

// TestUseGoOnvifClientWrongPassword checks that a wrong password is rejected
// with ter:NotAuthorized while PRE_AUTH actions still work.
func TestUseGoOnvifClientWrongPassword(t *testing.T) {
	dev := &testDevice{cred: onvif.Credentials{Username: "admin", Password: "s3cret"}}
	srv := newServer(t, dev)
	host := strings.TrimPrefix(srv.URL, "http://")

	// GetCapabilities is PRE_AUTH, so NewDevice succeeds.
	cam, err := goonvif.NewDevice(goonvif.DeviceParams{Xaddr: host, Username: "admin", Password: "wrong"})
	if err != nil {
		t.Fatalf("NewDevice: %v", err)
	}
	resp, err := cam.CallMethod(media.GetProfiles{})
	if err != nil {
		t.Fatalf("GetProfiles: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
	if !strings.Contains(string(body), "ter:NotAuthorized") {
		t.Errorf("body does not contain ter:NotAuthorized:\n%s", body)
	}
}

// TestUseGoOnvifClientAuthDisabled checks `auth: none`.
func TestUseGoOnvifClientAuthDisabled(t *testing.T) {
	dev := &testDevice{noAuth: true}
	srv := newServer(t, dev)
	host := strings.TrimPrefix(srv.URL, "http://")

	cam, err := goonvif.NewDevice(goonvif.DeviceParams{Xaddr: host})
	if err != nil {
		t.Fatalf("NewDevice: %v", err)
	}
	profiles, err := sdkmedia.Call_GetProfiles(context.Background(), cam, media.GetProfiles{})
	if err != nil {
		t.Fatalf("GetProfiles: %v", err)
	}
	if len(profiles.Profiles) != 1 {
		t.Fatalf("GetProfiles returned %d profiles, want 1", len(profiles.Profiles))
	}
}
