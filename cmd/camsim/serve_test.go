package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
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
	for _, mode := range []string{"ip", "port"} {
		p := writeConfig(t, fmt.Sprintf(`version: 1
network: {mode: %s}
sources: {default: {file: FIXTURE, fps: 15}}
defaults: {source: default}
cameras: [{name: cam}]
`, mode))
		err := runServe(context.Background(), p, quietLog(), nil)
		if err == nil || !strings.Contains(err.Error(), "not implemented yet") {
			t.Errorf("mode %s: error = %v, want not implemented", mode, err)
		}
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
	p := writeConfig(t, fmt.Sprintf(`version: 1
network:
  mode: path
  path: {listen_host: 127.0.0.1, rtsp_port: %d}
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
`, port))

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

	for _, url := range []string{
		"rtsp://admin:admin@127.0.0.1:" + strconv.Itoa(port) + "/gate-02/stream1",
		"rtsp://127.0.0.1:" + strconv.Itoa(port) + "/open/stream1",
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

func TestExampleConfigIsValid(t *testing.T) {
	cfg, err := config.Load("../../deploy/camsim.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Network.Mode != config.ModePath {
		t.Errorf("mode = %q, want path", cfg.Network.Mode)
	}
}
