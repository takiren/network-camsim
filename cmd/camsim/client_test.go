package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"

	"github.com/takiren/network-camsim/internal/api"
	"github.com/takiren/network-camsim/internal/camera"
	"github.com/takiren/network-camsim/internal/client"
	"github.com/takiren/network-camsim/internal/config"
)

// startDaemon runs `camsim serve` in-process with the given cameras section
// and returns the API URL. The daemon stops when the test ends.
func startDaemon(t *testing.T, cameras string) string {
	t.Helper()
	return startDaemonWith(t, func(cfg string) string { return writeConfig(t, cfg) }, "FIXTURE", cameras)
}

// startDaemonWith is startDaemon with the source file path given as
// source and the configuration written by write, which returns the path
// passed to serve -c.
func startDaemonWith(t *testing.T, write func(cfg string) string, source, cameras string) string {
	t.Helper()
	apiPort, rtspPort := freeTCPPort(t), freeTCPPort(t)
	p := write(fmt.Sprintf(`version: 1
api: {listen: 127.0.0.1:%d}
network:
  mode: path
  path: {listen_host: 127.0.0.1, rtsp_port: %d, onvif_port: %d}
rtsp: {transports: [tcp]}
sources: {default: {file: %s, fps: 15}}
defaults:
  source: default
  auth: {user: admin, password: admin}
%s`, apiPort, rtspPort, freeTCPPort(t), source, cameras))
	runDaemon(t, p)
	return fmt.Sprintf("http://127.0.0.1:%d", apiPort)
}

// runDaemon runs `camsim serve -c path` in-process until the test ends. It
// returns when all cameras are running.
func runDaemon(t *testing.T, path string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, path, quietLog(), func(*camera.Manager, *camera.PathStrategy) { close(ready) })
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("runServe returned %v after shutdown", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("serve did not shut down")
		}
	})
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("runServe: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timeout waiting for serve")
	}
}

type result struct {
	code           int
	stdout, stderr string
}

// camsim runs the CLI in-process.
func camsim(t *testing.T, stdin string, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(t.Context(), args, strings.NewReader(stdin), &out, &errb)
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

func mustRun(t *testing.T, args ...string) string {
	t.Helper()
	r := camsim(t, "", args...)
	if r.code != 0 {
		t.Fatalf("camsim %s: exit %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), r.code, r.stdout, r.stderr)
	}
	return r.stdout
}

func statusNames(t *testing.T, apiURL string) []string {
	t.Helper()
	var st api.Status
	out := mustRun(t, "status", "-o", "json", "--api", apiURL)
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("status -o json: %v\n%s", err, out)
	}
	var names []string
	for _, c := range st.Cameras {
		names = append(names, c.Name)
	}
	return names
}

func firstColumn(out string) []string {
	var names []string
	for line := range strings.Lines(out) {
		if f := strings.Fields(line); len(f) > 0 {
			names = append(names, f[0])
		}
	}
	return names
}

func TestCLIAddStatusRemove(t *testing.T) {
	apiURL := startDaemon(t, `cameras:
  - name: entrance
  - name: gate
    count: 2
`)
	if got, want := statusNames(t, apiURL), []string{"entrance", "gate-01", "gate-02"}; !slices.Equal(got, want) {
		t.Fatalf("initial cameras %v, want %v", got, want)
	}

	// add continues the numbering of the existing gate cameras.
	out := mustRun(t, "add", "gate", "--count", "3", "--password", "secret", "--api", apiURL)
	if got, want := firstColumn(out), []string{"gate-03", "gate-04", "gate-05"}; !slices.Equal(got, want) {
		t.Fatalf("add printed %v, want %v\n%s", got, want, out)
	}
	if !strings.Contains(out, "rtsp://127.0.0.1:") || !strings.Contains(out, "/gate-03/stream1") {
		t.Errorf("add output lacks the RTSP URL:\n%s", out)
	}
	if !strings.Contains(out, "/onvif/gate-03/device_service") {
		t.Errorf("add output lacks the ONVIF URL:\n%s", out)
	}
	// Without NAME, cam-NN are added one at a time.
	mustRun(t, "add", "--no-auth", "--api", apiURL)
	out = mustRun(t, "add", "--no-auth", "--model", "X1", "--api", apiURL)
	if got := firstColumn(out); !slices.Equal(got, []string{"cam-02"}) {
		t.Errorf("second add without NAME printed %v", got)
	}

	// The new camera streams with the password given on the command line.
	var st api.Status
	if err := json.Unmarshal([]byte(mustRun(t, "status", "-o", "json", "--api", apiURL)), &st); err != nil {
		t.Fatal(err)
	}
	var gate04 api.Camera
	for _, c := range st.Cameras {
		if c.Name == "gate-04" {
			gate04 = c
		}
	}
	u, err := base.ParseURL(strings.Replace(gate04.RTSPURL, "rtsp://", "rtsp://admin:secret@", 1))
	if err != nil {
		t.Fatalf("gate-04 URL %q: %v", gate04.RTSPURL, err)
	}
	rc := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host}
	if err := rc.Start(); err != nil {
		t.Fatal(err)
	}
	_, _, err = rc.Describe(u)
	rc.Close()
	if err != nil {
		t.Errorf("DESCRIBE %s: %v", u, err)
	}

	// Table output.
	out = mustRun(t, "status", "--api", apiURL)
	for _, want := range []string{"mode=path", "cameras: 8 (running 8, faulted 0)", "NAME", "RTSP", "ONVIF", "ONVIF PORT", "gate-05", "cam-02", "/onvif/gate-05/device_service"} {
		if !strings.Contains(out, want) {
			t.Errorf("status output lacks %q:\n%s", want, out)
		}
	}
	if re := fmt.Sprintf(`gate-04 .*/device_service +%d +running`, gate04.ONVIFPort); gate04.ONVIFPort == 0 || !regexp.MustCompile(re).MatchString(out) {
		t.Errorf("status output lacks %q:\n%s", re, out)
	}
	out = mustRun(t, "status", "cam-02", "--api", apiURL)
	for _, want := range []string{"name:", "cam-02", "auth:", "none", "X1", "/cam-02/stream1", "/onvif/cam-02/device_service", "/cam-02/snapshot.jpg"} {
		if !strings.Contains(out, want) {
			t.Errorf("status cam-02 output lacks %q:\n%s", want, out)
		}
	}
	if re := fmt.Sprintf(`onvif port: +%d\n`, gate04.ONVIFPort); !regexp.MustCompile(re).MatchString(out) {
		t.Errorf("status cam-02 output lacks %q:\n%s", re, out)
	}
	var d api.CameraDetail
	if err := json.Unmarshal([]byte(mustRun(t, "status", "gate-03", "-o", "json", "--api", apiURL)), &d); err != nil {
		t.Fatal(err)
	}
	if d.Auth.Password != "secret" || d.Auth.User != "admin" {
		t.Errorf("gate-03 auth = %+v", d.Auth)
	}

	// remove by glob and by name; the removed names are printed.
	out = mustRun(t, "remove", "gate-0[1-3]", "cam-01", "--api", apiURL)
	if got, want := firstColumn(out), []string{"gate-01", "gate-02", "gate-03", "cam-01"}; !slices.Equal(got, want) {
		t.Errorf("remove printed %v, want %v", got, want)
	}
	if got, want := statusNames(t, apiURL), []string{"entrance", "gate-04", "gate-05", "cam-02"}; !slices.Equal(got, want) {
		t.Errorf("cameras after remove %v, want %v", got, want)
	}

	// Missing names and empty globs fail, but the rest is processed.
	r := camsim(t, "", "remove", "nope", "none-*", "gate-04", "--api", apiURL)
	if r.code != exitError || !strings.Contains(r.stderr, "not found") || !strings.Contains(r.stderr, `no cameras match "none-*"`) {
		t.Errorf("remove of missing cameras: %+v", r)
	}
	if got := firstColumn(r.stdout); !slices.Equal(got, []string{"gate-04"}) {
		t.Errorf("remove printed %v, want gate-04", got)
	}

	// An add the API rejects exits with 1.
	r = camsim(t, "", "add", "entrance", "--api", apiURL)
	if r.code != exitError || !strings.Contains(r.stderr, "duplicate camera name") {
		t.Errorf("duplicate add: %+v", r)
	}

	out = mustRun(t, "remove", "--all", "--api", apiURL)
	if got, want := firstColumn(out), []string{"entrance", "gate-05", "cam-02"}; !slices.Equal(got, want) {
		t.Errorf("remove --all printed %v, want %v", got, want)
	}
	if got := statusNames(t, apiURL); len(got) != 0 {
		t.Errorf("cameras after remove --all: %v", got)
	}
	// --all with nothing left is fine.
	mustRun(t, "remove", "--all", "--api", apiURL)
}

func TestCLIAddFromFile(t *testing.T) {
	apiURL := startDaemon(t, "cameras: [{name: entrance}]\n")

	file := filepath.Join(t.TempDir(), "cams.yaml")
	if err := os.WriteFile(file, []byte(`cameras:
  - name: lobby
    auth: none
  - name: gate
    count: 2
    device: {manufacturer: Acme}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	out := mustRun(t, "add", "-f", file, "--api", apiURL)
	if got, want := firstColumn(out), []string{"lobby", "gate-01", "gate-02"}; !slices.Equal(got, want) {
		t.Errorf("add -f printed %v, want %v", got, want)
	}

	// A bare list on stdin.
	r := camsim(t, "- name: side\n", "add", "-f", "-", "--api", apiURL)
	if r.code != 0 || strings.TrimSpace(firstColumn(r.stdout)[0]) != "side" {
		t.Errorf("add -f -: %+v", r)
	}

	if got, want := statusNames(t, apiURL), []string{"entrance", "lobby", "gate-01", "gate-02", "side"}; !slices.Equal(got, want) {
		t.Errorf("cameras %v, want %v", got, want)
	}
}

func TestCLIConfigExport(t *testing.T) {
	apiURL := startDaemon(t, `cameras:
  - name: gate
    count: 3
    auth: {password: gatepass}
`)
	mustRun(t, "add", "gate", "--count", "2", "--api", apiURL)
	mustRun(t, "remove", "gate-02", "--api", apiURL)

	out := mustRun(t, "config", "export", "--api", apiURL)
	cfg, err := config.Parse([]byte(out))
	if err != nil {
		t.Fatalf("exported config: %v\n%s", err, out)
	}
	cams, err := cfg.ResolveCameras()
	if err != nil {
		t.Fatalf("exported config: %v\n%s", err, out)
	}
	var names []string
	for _, c := range cams {
		names = append(names, c.Name)
	}
	if want := []string{"gate-01", "gate-03", "gate-04", "gate-05"}; !slices.Equal(names, want) {
		t.Errorf("exported cameras %v, want %v\n%s", names, want, out)
	}
	if cams[0].Auth.Password != "gatepass" || cams[2].Auth.Password != "admin" {
		t.Errorf("exported auth: %+v / %+v", cams[0].Auth, cams[2].Auth)
	}
}

func TestCLIConfigExportRelativeConfig(t *testing.T) {
	// serve -c with a relative path and a relative source: the export must
	// still name the source by an absolute path.
	fixture, err := os.ReadFile("../../internal/media/testdata/160x120_15fps_gop15.h264")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.h264"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	apiURL := startDaemonWith(t, func(cfg string) string {
		if err := os.WriteFile("camsim.yaml", []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		return "camsim.yaml"
	}, "a.h264", "cameras: [{name: entrance}]\n")

	out := mustRun(t, "config", "export", "--api", apiURL)
	t.Chdir(t.TempDir()) // load it from elsewhere
	exported := filepath.Join(t.TempDir(), "exported.yaml")
	if err := os.WriteFile(exported, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(exported)
	if err != nil {
		t.Fatalf("exported config: %v\n%s", err, out)
	}
	if f := cfg.Sources["default"].File; !filepath.IsAbs(f) || filepath.Base(f) != "a.h264" {
		t.Errorf("exported source file %q\n%s", f, out)
	}
	if _, err := camera.LoadSources(cfg.Sources); err != nil {
		t.Errorf("exported sources do not load: %v", err)
	}
}

func TestCLIAddCountOneWithIP(t *testing.T) {
	apiURL := startDaemon(t, "cameras: [{name: gate, count: 2}]\n")
	out := mustRun(t, "add", "gate", "--count", "1", "--ip", "172.30.1.9", "--api", apiURL)
	if got := firstColumn(out); !slices.Equal(got, []string{"gate-03"}) {
		t.Errorf("add printed %v", got)
	}
	var d api.CameraDetail
	if err := json.Unmarshal([]byte(mustRun(t, "status", "gate-03", "-o", "json", "--api", apiURL)), &d); err != nil {
		t.Fatal(err)
	}
	if d.IP != "172.30.1.9" {
		t.Errorf("gate-03 ip = %q", d.IP)
	}
}

func TestCLIRemovePartialFailure(t *testing.T) {
	// The API removed some cameras before failing: they are still printed.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(api.Error{Error: "boom", Removed: []string{"g-1", "g-2"}})
	}))
	defer srv.Close()
	for _, args := range [][]string{{"remove", "g-*"}, {"remove", "--all"}} {
		r := camsim(t, "", append(args, "--api", srv.URL)...)
		if r.code != exitError || !strings.Contains(r.stderr, "boom") {
			t.Errorf("%v: %+v", args, r)
		}
		if got := firstColumn(r.stdout); !slices.Equal(got, []string{"g-1", "g-2"}) {
			t.Errorf("%v printed %v", args, got)
		}
	}
}

func TestCLIUsageErrors(t *testing.T) {
	// None of these reach the API, so no daemon is needed.
	const api = "http://127.0.0.1:1"
	for _, args := range [][]string{
		{"nosuchcommand"},
		{"status", "--nosuchflag"},
		{"status", "a", "b"},
		{"status", "-o", "xml", "--api", api},
		{"add", "a", "b"},
		{"add", "Bad_Name", "--api", api},
		{"add", "gate", "--count", "0", "--api", api},
		{"add", "gate", "--count", "2", "--ip", "10.0.0.1", "--api", api},
		{"add", "gate", "--onvif-port", "0", "--api", api},
		{"add", "gate", "--onvif-port", "65536", "--api", api},
		{"add", "--onvif-port", "18001", "-f", "x.yaml", "--api", api},
		{"add", "gate", "--no-auth", "--user", "u", "--api", api},
		{"add", "gate", "-f", "x.yaml", "--api", api},
		{"add", "--source", "s", "-f", "x.yaml", "--api", api},
		{"add", "-f", "/nonexistent/cams.yaml", "--api", api},
		{"remove", "--api", api},
		{"remove", "a", "--all", "--api", api},
		{"remove", "[", "--api", api},
		{"config", "export", "extra"},
		{"version", "extra"},
		{"status", "--api", "ftp://x"},
	} {
		r := camsim(t, "", args...)
		if r.code != exitUsage {
			t.Errorf("camsim %s: exit %d, want %d (stderr %q)", strings.Join(args, " "), r.code, exitUsage, r.stderr)
		}
	}
}

func TestCLIUnreachable(t *testing.T) {
	apiURL := fmt.Sprintf("127.0.0.1:%d", freeTCPPort(t)) // nothing listens there
	for _, args := range [][]string{
		{"status"},
		{"status", "x"},
		{"add", "x"},
		{"remove", "x"},
		{"remove", "x-*"},
		{"remove", "--all"},
		{"config", "export"},
	} {
		r := camsim(t, "", append(args, "--api", apiURL)...)
		if r.code != exitUnreachable || !strings.Contains(r.stderr, "cannot connect") {
			t.Errorf("camsim %s: exit %d, want %d (stderr %q)", strings.Join(args, " "), r.code, exitUnreachable, r.stderr)
		}
	}
}

func TestCLIAPIFromEnv(t *testing.T) {
	apiURL := startDaemon(t, "cameras: [{name: entrance}]\n")
	t.Setenv(client.EnvAPI, apiURL)
	if got := firstColumn(mustRun(t, "add", "lobby")); !slices.Equal(got, []string{"lobby"}) {
		t.Errorf("add printed %v", got)
	}
	// --api wins over the environment.
	t.Setenv(client.EnvAPI, "http://127.0.0.1:1")
	if got := statusNames(t, apiURL); !slices.Equal(got, []string{"entrance", "lobby"}) {
		t.Errorf("cameras %v", got)
	}
}

func TestFormatUptime(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                                     "0s",
		12*time.Second + 300*time.Millisecond: "12s",
		4*time.Minute + 5*time.Second:         "4m05s",
		2*time.Hour + 13*time.Minute + 59*time.Second: "2h13m",
	} {
		if got := formatUptime(d); got != want {
			t.Errorf("formatUptime(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestStatusWithoutONVIF(t *testing.T) {
	c := api.Camera{Name: "cam-01", Address: "127.0.0.1", RTSPURL: "rtsp://127.0.0.1/cam-01/stream1", State: "running"}
	var table, detail bytes.Buffer
	if err := printStatus(&table, &api.Status{Cameras: []api.Camera{c}}); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`/stream1 +- +- +running +0 +-\n`).MatchString(table.String()) {
		t.Errorf("status output:\n%s", table.String())
	}
	if err := printCameraDetail(&detail, &api.CameraDetail{Camera: c}); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`onvif: +-\nonvif port: +-\n`).MatchString(detail.String()) {
		t.Errorf("status cam-01 output:\n%s", detail.String())
	}
}
