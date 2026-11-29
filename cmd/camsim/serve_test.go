package main

import (
	"context"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"go.uber.org/goleak"

	"github.com/takiren/network-camsim/internal/camera"
	"github.com/takiren/network-camsim/internal/config"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	fixture, err := filepath.Abs("../../internal/media/testdata/160x120_15fps_gop15.h264")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "camsim.yaml")
	body = strings.ReplaceAll(body, "FIXTURE", fixture)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestServeRejectsUnimplementedModes(t *testing.T) {
	p := writeConfig(t, `version: 1
network: {mode: port}
sources: {default: {file: FIXTURE, fps: 15}}
defaults: {source: default}
cameras: [{name: cam}]
`)
	err := runServe(context.Background(), p, quietLog(), nil)
	if err == nil || !strings.Contains(err.Error(), "not implemented yet") {
		t.Errorf("error = %v, want not implemented", err)
	}
}

func TestServeIPModeSetupError(t *testing.T) {
	// The interface does not exist (and outside Linux ip mode is not
	// supported at all), so startup fails before any camera is added.
	p := writeConfig(t, `version: 1
network:
  mode: ip
  ip: {interface: camsimnone0}
sources: {default: {file: FIXTURE, fps: 15}}
defaults: {source: default}
cameras: [{name: cam}]
`)
	err := runServe(context.Background(), p, quietLog(), nil)
	if err == nil || !strings.Contains(err.Error(), "ip mode") {
		t.Errorf("error = %v, want an ip mode setup error", err)
	}
}

func TestServeBadSource(t *testing.T) {
	p := writeConfig(t, `version: 1
sources: {default: {file: /nonexistent.h264, fps: 15}}
defaults: {source: default}
cameras: [{name: cam}]
`)
	if err := runServe(context.Background(), p, quietLog(), nil); err == nil {
		t.Fatal("runServe succeeded with a missing source file")
	}
}

func TestServePathMode(t *testing.T) {
	// TCP only, so the test does not depend on free UDP ports.
	port := freeTCPPort(t)
	httpPort := freeTCPPort(t)
	p := writeConfig(t, fmt.Sprintf(`version: 1
api: {listen: 127.0.0.1:%d}
network:
  mode: path
  path: {listen_host: 127.0.0.1, rtsp_port: %d, onvif_port: %d}
rtsp: {transports: [tcp]}
sources: {default: {file: FIXTURE, fps: 15}}
defaults:
  source: default
  auth: {user: admin, password: admin}
cameras:
  - name: gate
    count: 2
  - name: open
    auth: none
`, freeTCPPort(t), port, httpPort))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan *camera.Manager, 1)
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, p, quietLog(), func(m *camera.Manager, _ *camera.PathStrategy) { ready <- m })
	}()

	var mgr *camera.Manager
	select {
	case mgr = <-ready:
	case err := <-done:
		t.Fatalf("runServe: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timeout waiting for serve")
	}
	if n := len(mgr.List()); n != 3 {
		t.Errorf("%d cameras, want 3", n)
	}

	// ONVIF GetStreamUri on the shared HTTP port returns the RTSP URL.
	httpBase := "http://127.0.0.1:" + strconv.Itoa(httpPort)
	streamURI := onvifStreamURI(t, httpBase+"/onvif/open/media_service")
	if want := "rtsp://127.0.0.1:" + strconv.Itoa(port) + "/open/stream1"; streamURI != want {
		t.Errorf("GetStreamUri = %q, want %q", streamURI, want)
	}
	// The snapshot defaults to the source file with a .jpg extension.
	resp, err := http.Get(httpBase + "/open/snapshot.jpg")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Errorf("snapshot: status %d, type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	for _, url := range []string{
		"rtsp://admin:admin@127.0.0.1:" + strconv.Itoa(port) + "/gate-02/stream1",
		streamURI,
	} {
		u, err := base.ParseURL(url)
		if err != nil {
			t.Fatal(err)
		}
		c := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		_, _, err = c.Describe(u)
		c.Close()
		if err != nil {
			t.Errorf("DESCRIBE %s: %v", url, err)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServe returned %v after shutdown", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not shut down")
	}
}

// onvifStreamURI calls GetStreamUri without credentials and returns the URI.
func onvifStreamURI(t *testing.T, mediaURL string) string {
	t.Helper()
	const env = `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body>` +
		`<GetStreamUri xmlns="http://www.onvif.org/ver10/media/wsdl"><ProfileToken>main</ProfileToken></GetStreamUri>` +
		`</s:Body></s:Envelope>`
	resp, err := http.Post(mediaURL, "application/soap+xml", strings.NewReader(env))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`<tt:Uri>([^<]*)</tt:Uri>`).FindSubmatch(body)
	if resp.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("GetStreamUri: status %d\n%s", resp.StatusCode, body)
	}
	return html.UnescapeString(string(m[1]))
}

func TestExampleConfigsAreValid(t *testing.T) {
	for file, mode := range map[string]string{
		"../../deploy/camsim.example.yaml": config.ModePath,
		"../../deploy/camsim.yaml":         config.ModeIP,
	} {
		cfg, err := config.Load(file)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Network.Mode != mode {
			t.Errorf("%s: mode = %q, want %q", file, cfg.Network.Mode, mode)
		}
		if _, err := cfg.ResolveCameras(); err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}
}
