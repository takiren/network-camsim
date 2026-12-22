package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/takiren/network-camsim/internal/api"
	"github.com/takiren/network-camsim/internal/config"
)

// freeTCPPorts returns the first of n consecutive TCP ports that were free on
// 127.0.0.1 a moment ago. They are below the ephemeral ranges of Linux and
// macOS, so outgoing connections do not take them.
func freeTCPPorts(t *testing.T, n int) int {
	t.Helper()
search:
	for first := 20000 + os.Getpid()%5000; first+n < 32768; first += n {
		var lns []net.Listener
		for p := first; p < first+n; p++ {
			l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
			if err != nil {
				break
			}
			lns = append(lns, l)
		}
		for _, l := range lns {
			l.Close()
		}
		if len(lns) < n {
			continue search
		}
		return first
	}
	t.Fatalf("no %d consecutive free ports", n)
	return 0
}

// writePortConfig writes a port-mode configuration whose ONVIF range is the n
// ports starting at first, and returns its path and the API URL.
func writePortConfig(t *testing.T, first, n int, cameras string) (path, apiURL string) {
	t.Helper()
	apiPort := freeTCPPort(t)
	return writeConfig(t, fmt.Sprintf(`version: 1
api: {listen: 127.0.0.1:%d}
network:
  mode: port
  path: {listen_host: 127.0.0.1, rtsp_port: %d}
  port: {onvif_ports: %d-%d}
rtsp: {transports: [tcp]}
sources: {default: {file: FIXTURE, fps: 15}}
defaults: {source: default}
%s`, apiPort, freeTCPPort(t), first, first+n-1, cameras)), fmt.Sprintf("http://127.0.0.1:%d", apiPort)
}

func statusCameras(t *testing.T, apiURL string) []api.Camera {
	t.Helper()
	var st api.Status
	if err := json.Unmarshal([]byte(mustRun(t, "status", "-o", "json", "--api", apiURL)), &st); err != nil {
		t.Fatal(err)
	}
	return st.Cameras
}

// TestServePortMode100 starts 100 cameras (90 automatic, 10 fixed in the
// middle of the range) and checks that each one answers on its own port.
func TestServePortMode100(t *testing.T) {
	first := freeTCPPorts(t, 100)
	path, apiURL := writePortConfig(t, first, 100, fmt.Sprintf(`cameras:
  - {name: gate, count: 90}
  - {name: lobby, count: 10, onvif_port: %d}
`, first+40))
	runDaemon(t, path)

	cams := statusCameras(t, apiURL)
	if len(cams) != 100 {
		t.Fatalf("%d cameras, want 100", len(cams))
	}
	for i, c := range cams {
		port := first + i // gate-01..40, below the fixed ports
		switch {
		case i >= 90:
			port = first + 40 + i - 90 // lobby
		case i >= 40:
			port = first + 10 + i // gate-41..90, above them
		}
		base := fmt.Sprintf("http://127.0.0.1:%d", port)
		if c.ONVIFURL != base+"/onvif/device_service" || c.SnapshotURL != base+"/snapshot.jpg" {
			t.Errorf("%s: onvif %s, snapshot %s, want port %d", c.Name, c.ONVIFURL, c.SnapshotURL, port)
			continue
		}
		if uri := onvifStreamURI(t, base+"/onvif/media_service"); uri != c.RTSPURL || !strings.HasSuffix(uri, "/"+c.Name+"/stream1") {
			t.Errorf("%s: GetStreamUri = %q, status says %q", c.Name, uri, c.RTSPURL)
		}
		resp, err := http.Get(c.SnapshotURL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: snapshot status %d", c.Name, resp.StatusCode)
		}
	}
	http.DefaultClient.CloseIdleConnections()
}

func TestCLIPortMode(t *testing.T) {
	first := freeTCPPorts(t, 10)
	path, apiURL := writePortConfig(t, first, 10, "cameras: [{name: entrance}]\n")
	runDaemon(t, path)
	onvif := func(port int) string { return fmt.Sprintf("http://127.0.0.1:%d/onvif/device_service", port) }
	// ports runs a command and returns "name=port offset" for its output lines.
	added := func(args ...string) []string {
		t.Helper()
		var out []string
		for line := range strings.Lines(mustRun(t, append(args, "--api", apiURL)...)) {
			f := strings.Fields(line)
			if len(f) != 3 {
				t.Fatalf("add printed %q, want name, RTSP and ONVIF URL", line)
			}
			for off := range 10 {
				if f[2] == onvif(first+off) {
					out = append(out, fmt.Sprintf("%s=%d", f[0], off))
				}
			}
		}
		return out
	}
	check := func(got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("added %v, want %v", got, want)
		}
	}
	check(added("add", "lobby", "--count", "3", "--onvif-port", fmt.Sprint(first+2)), "lobby-01=2", "lobby-02=3", "lobby-03=4")
	check(added("add", "gate", "--count", "2"), "gate-01=1", "gate-02=5")
	// A removed camera gives its port back.
	mustRun(t, "remove", "lobby-02", "--api", apiURL)
	check(added("add", "side"), "side=3")

	r := camsim(t, "", "add", "x", "--onvif-port", fmt.Sprint(first+1), "--api", apiURL)
	if r.code != exitError || !strings.Contains(r.stderr, "duplicate camera ONVIF port") || !strings.Contains(r.stderr, `"gate-01"`) {
		t.Errorf("add with a used port: %+v", r)
	}

	// The export keeps fixed ports only, one per camera.
	cfg, err := config.Parse([]byte(mustRun(t, "config", "export", "--api", apiURL)))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, c := range cfg.Cameras {
		if c.ONVIFPort != nil {
			got[c.Name] = *c.ONVIFPort - first
		}
	}
	if len(got) != 2 || got["lobby-01"] != 2 || got["lobby-03"] != 4 {
		t.Errorf("exported fixed ports (offsets) = %v", got)
	}
	if cfg.Network.Mode != config.ModePort || cfg.Network.Port.ONVIFPorts != fmt.Sprintf("%d-%d", first, first+9) {
		t.Errorf("exported network = %+v", cfg.Network)
	}
}

func TestServePortModePortInUse(t *testing.T) {
	first := freeTCPPorts(t, 3)
	path, _ := writePortConfig(t, first, 3, "cameras: [{name: gate, count: 2}]\n")
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", first+1))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	err = runServe(context.Background(), path, quietLog(), nil)
	if err == nil {
		t.Fatal("runServe succeeded with a port in use")
	}
	for _, want := range []string{`camera "gate-02"`, fmt.Sprintf("ONVIF port %d is already in use", first+1)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "gate-01") {
		t.Errorf("error %q blames gate-01", err)
	}
}

// TestPortComposeMatchesConfig: deploy/compose.port.yaml must publish the ports
// that deploy/camsim.port.yaml uses, under the same numbers, and the Control
// API on the loopback address only.
func TestPortComposeMatchesConfig(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("../../deploy", "compose.port.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("../../deploy/camsim.port.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r, rtsp := cfg.Network.Port.ONVIFPorts, cfg.Network.Path.RTSPPort
	for _, want := range []string{
		fmt.Sprintf("- \"${CAMSIM_BIND:-127.0.0.1}:%s:%s\"", r, r),
		fmt.Sprintf("- \"${CAMSIM_BIND:-127.0.0.1}:%d:%d\"", rtsp, rtsp),
		"- \"127.0.0.1:9000:9000\"",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("compose.port.yaml does not publish %s", want)
		}
	}
}
