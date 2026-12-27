package config

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// base is a minimal valid document; tests append network/cameras sections.
const base = `version: 1
sources:
  default:
    file: /media/sample.h264
    fps: 15
defaults:
  source: default
`

const ipMode = `network:
  mode: ip
  ip:
    pool: 172.30.1.0/24
`

func TestLoadExample(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "example.yaml"))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	cams, err := cfg.ResolveCameras()
	if err != nil {
		t.Fatalf("ResolveCameras() error = %v", err)
	}

	var names []string
	for _, c := range cams {
		names = append(names, c.Name)
	}
	want := []string{"entrance", "gate-01", "gate-02", "gate-03", "gate-04", "gate-05",
		"gate-06", "gate-07", "gate-08", "gate-09", "gate-10", "back-door"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}

	entrance, gate, back := cams[0], cams[1], cams[11]
	if want := (Auth{Enabled: true, User: "admin", Password: "admin"}); entrance.Auth != want {
		t.Errorf("entrance auth = %+v, want %+v", entrance.Auth, want)
	}
	if want := (Auth{Enabled: true, User: "admin", Password: "gatepass"}); gate.Auth != want {
		t.Errorf("gate auth = %+v, want %+v", gate.Auth, want)
	}
	if back.Auth.Enabled {
		t.Errorf("back-door auth = %+v, want disabled", back.Auth)
	}
	if want := netip.MustParseAddr("172.30.1.50"); back.IP != want {
		t.Errorf("back-door ip = %v, want %v", back.IP, want)
	}
	if entrance.IP.IsValid() {
		t.Errorf("entrance ip = %v, want unset", entrance.IP)
	}
	if entrance.Source != "default" {
		t.Errorf("entrance source = %q, want default", entrance.Source)
	}
	wantDev := Device{
		Manufacturer: "CamSim", Model: "VirtualCam-1", Firmware: "0.1.0",
		Serial: SerialNumber("entrance"), HardwareID: HardwareID("entrance"),
	}
	if entrance.Device != wantDev {
		t.Errorf("entrance device = %+v, want %+v", entrance.Device, wantDev)
	}

	if len(back.Faults.Steps) != 1 || back.Faults.Steps[0].Offline == nil ||
		back.Faults.Steps[0].After.D() != time.Minute || back.Faults.Steps[0].For.D() != 30*time.Second {
		t.Errorf("back-door faults = %+v, want one offline step after 60s for 30s", back.Faults)
	}
	if !entrance.Faults.IsEmpty() {
		t.Errorf("entrance faults = %+v, want empty", entrance.Faults)
	}
}

func TestParseAppliesDefaults(t *testing.T) {
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	want := Config{
		Version: 1,
		API:     API{Listen: "127.0.0.1:9000"},
		Network: Network{
			Mode: ModePath,
			IP:   IPNetwork{Interface: "eth0", Pool: "172.30.1.0/24", PrefixLen: 16},
			Path: PathNetwork{ListenHost: "0.0.0.0", RTSPPort: 8554, ONVIFPort: 8080},
			Port: PortNetwork{ONVIFPorts: "18001-18999"},
		},
		RTSP:  RTSP{Port: 554, UDPRTPPort: 8000, Transports: []string{"tcp", "udp"}},
		ONVIF: ONVIF{Port: 80, AuthTimeTolerance: 5 * time.Minute},
		Sources: map[string]Source{
			"default": {File: "/media/sample.h264", FPS: 15, Snapshot: "/media/sample.jpg"},
		},
		Defaults: CameraSettings{Source: ptr("default")},
	}
	if !reflect.DeepEqual(*cfg, want) {
		t.Errorf("Parse() =\n%+v\nwant\n%+v", *cfg, want)
	}
}

func TestParseKeepsExplicitValues(t *testing.T) {
	cfg, err := Parse([]byte(base + `rtsp:
  transports: [tcp]
onvif:
  auth_time_tolerance: 90s
`))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if !reflect.DeepEqual(cfg.RTSP.Transports, []string{"tcp"}) {
		t.Errorf("transports = %v, want [tcp]", cfg.RTSP.Transports)
	}
	if cfg.ONVIF.AuthTimeTolerance != 90*time.Second {
		t.Errorf("auth_time_tolerance = %v, want 90s", cfg.ONVIF.AuthTimeTolerance)
	}
}

// TestParseDecodesOntoDefaults pins the goccy/go-yaml behavior Parse relies
// on: decoding onto a pre-filled Config keeps the defaults of omitted nested
// fields, replaces slices as a whole, and leaves sections that are null or
// empty untouched.
func TestParseDecodesOntoDefaults(t *testing.T) {
	tests := []struct {
		name   string
		doc    string
		mutate func(c *Config) // expected changes relative to the defaults
	}{
		{"nested field keeps siblings", "network:\n  path:\n    rtsp_port: 1554\n", func(c *Config) {
			c.Network.Path.RTSPPort = 1554
		}},
		{"deeper nesting keeps other sections", "network:\n  ip:\n    pool: 10.9.0.0/24\n", func(c *Config) {
			c.Network.IP.Pool = "10.9.0.0/24"
		}},
		{"slice replaced as a whole", "rtsp: {transports: [udp]}\n", func(c *Config) {
			c.RTSP.Transports = []string{"udp"}
		}},
		{"null section", "network:\nrtsp: null\n", func(*Config) {}},
		{"empty mapping section", "onvif: {}\n", func(*Config) {}},
		{"null nested section", "network:\n  ip:\n", func(*Config) {}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(base + tt.doc))
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			want := defaultConfig()
			tt.mutate(&want)
			if cfg.API != want.API || cfg.ONVIF != want.ONVIF ||
				!reflect.DeepEqual(cfg.Network, want.Network) || !reflect.DeepEqual(cfg.RTSP, want.RTSP) {
				t.Errorf("got api=%+v network=%+v rtsp=%+v onvif=%+v\nwant api=%+v network=%+v rtsp=%+v onvif=%+v",
					cfg.API, cfg.Network, cfg.RTSP, cfg.ONVIF, want.API, want.Network, want.RTSP, want.ONVIF)
			}
		})
	}
}

func TestParseEmptyDocumentUsesDefaults(t *testing.T) {
	for _, doc := range []string{"", "# only a comment\n"} {
		_, err := Parse([]byte(doc))
		if err == nil {
			t.Fatalf("Parse(%q) error = nil, want version error", doc)
		}
		// Only the missing version must be reported, not zeroed ports etc.
		if got, want := err.Error(), "invalid config: version: must be 1, got 0"; got != want {
			t.Errorf("Parse(%q) error = %q, want %q", doc, got, want)
		}
	}
}

func TestParseExplicitZeroValues(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want string // empty: valid
	}{
		{"udp_rtp_port 0", "rtsp: {udp_rtp_port: 0}\n", "rtsp.udp_rtp_port: must be between 1 and 65534 (RTCP uses +1), got 0"},
		{"rtsp port 0", "rtsp: {port: 0}\n", "rtsp.port: must be between 1 and 65535, got 0"},
		{"onvif_port 0", "network: {path: {onvif_port: 0}}\n", "network.path.onvif_port: must be between 1 and 65535, got 0"},
		{"prefix_len 0", "network: {mode: ip, ip: {prefix_len: 0}}\n", "network.ip.prefix_len: must be between 1 and 32, got 0"},
		{"empty mode", "network: {mode: \"\"}\n", `network.mode: must be one of ip, path, port; got ""`},
		{"empty pool", "network: {mode: ip, ip: {pool: \"\"}}\n", "network.ip.pool"},
		{"empty interface", "network: {mode: ip, ip: {interface: \"\"}}\n", "network.ip.interface: must not be empty"},
		{"empty api listen", "api: {listen: \"\"}\n", "api.listen"},
		{"zero tolerance is allowed", "onvif: {auth_time_tolerance: 0s}\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(base + tt.doc))
			checkErr(t, err, tt.want)
			if tt.want == "" && cfg.ONVIF.AuthTimeTolerance != 0 {
				t.Errorf("auth_time_tolerance = %v, want 0", cfg.ONVIF.AuthTimeTolerance)
			}
		})
	}
}

func TestLoadResolvesRelativePaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "camsim.yaml")
	doc := `version: 1
sources:
  rel:
    file: media/a.h264
    fps: 15
  abs:
    file: /abs/b.h264
    fps: 15
    snapshot: snap/b.jpg
  slides:
    dir: photos/cam1
  slides-custom:
    dir: /abs/photos
    interval: 10s
    fps: 2
    order: sequential
`
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	want := map[string]Source{
		"rel":           {File: filepath.Join(dir, "media/a.h264"), FPS: 15, Snapshot: filepath.Join(dir, "media/a.jpg")},
		"abs":           {File: "/abs/b.h264", FPS: 15, Snapshot: filepath.Join(dir, "snap/b.jpg")},
		"slides":        {Dir: filepath.Join(dir, "photos/cam1"), FPS: DefaultImageFPS, Interval: DefaultImageInterval, Order: OrderRandom},
		"slides-custom": {Dir: "/abs/photos", FPS: 2, Interval: 10 * time.Second, Order: OrderSequential},
	}
	if !reflect.DeepEqual(cfg.Sources, want) {
		t.Errorf("sources = %+v, want %+v", cfg.Sources, want)
	}
}

func TestLoadRelativeConfigPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "camsim.yaml"), []byte("version: 1\nsources: {rel: {file: a.h264, fps: 15}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	cfg, err := Load("camsim.yaml")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	wd, err := os.Getwd() // dir with symlinks resolved, as filepath.Abs sees it
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Sources["rel"].File, filepath.Join(wd, "a.h264"); got != want {
		t.Errorf("file = %q, want %q", got, want)
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "nope.yaml"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Load() error = %v, want ErrNotExist", err)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want []string // substrings that must all appear in the error
	}{
		{"unknown top-level field", base + "bogus: 1\n", []string{"bogus"}},
		{"unknown camera field", base + "cameras:\n  - name: a\n    tint: red\n", []string{"tint"}},
		{"unknown auth field", base + "cameras:\n  - name: a\n    auth: {user: u, pass: p}\n", []string{"pass"}},
		{"unknown device field", base + "cameras:\n  - name: a\n    device: {vendor: x}\n", []string{"vendor"}},
		{"auth scalar other than none", base + "cameras:\n  - name: a\n    auth: off\n", []string{`must be "none"`}},
		{"malformed yaml", "version: [1\n", []string{"parse config"}},
		{"missing version", "sources:\n  s: {file: a.h264, fps: 1}\n", []string{"version: must be 1, got 0"}},
		{"wrong version", strings.Replace(base, "version: 1", "version: 2", 1), []string{"version: must be 1, got 2"}},
		{"bad api listen", base + "api: {listen: 9000}\n", []string{"api.listen"}},
		{"bad api port", base + "api: {listen: \":99999\"}\n", []string{"api.listen", "invalid port"}},
		{"bad mode", base + "network: {mode: bridge}\n", []string{"network.mode", `"bridge"`}},
		{"bad pool", base + "network: {mode: ip, ip: {pool: 172.30.1.0}}\n", []string{"network.ip.pool"}},
		{"pool with host bits", base + "network: {mode: ip, ip: {pool: 172.30.1.5/24}}\n", []string{"host bits", "172.30.1.0/24"}},
		{"prefix_len too large", base + "network: {mode: ip, ip: {prefix_len: 33}}\n", []string{"network.ip.prefix_len", "between 1 and 32"}},
		{"prefix_len narrower than pool", base + "network: {mode: ip, ip: {pool: 172.30.0.0/16, prefix_len: 24}}\n", []string{"narrower than the pool"}},
		{"same ip-mode ports", base + "network: {mode: ip}\nrtsp: {port: 80}\n", []string{"rtsp.port and onvif.port must differ"}},
		{"same path-mode ports", base + "network: {path: {rtsp_port: 8080}}\n", []string{"rtsp_port and network.path.onvif_port must differ"}},
		{"port out of range", base + "rtsp: {port: 70000}\n", []string{"rtsp.port: must be between 1 and 65535"}},
		{"negative port", base + "onvif: {port: -1}\n", []string{"onvif.port"}},
		{"udp port without room for rtcp", base + "rtsp: {udp_rtp_port: 65535}\n", []string{"rtsp.udp_rtp_port"}},
		{"empty transports", base + "rtsp: {transports: []}\n", []string{"rtsp.transports: must not be empty"}},
		{"bad transport", base + "rtsp: {transports: [tcp, sctp]}\n", []string{"rtsp.transports[1]", `"sctp"`}},
		{"duplicate transport", base + "rtsp: {transports: [udp, udp]}\n", []string{"rtsp.transports[1]: duplicate"}},
		{"negative tolerance", base + "onvif: {auth_time_tolerance: -1s}\n", []string{"onvif.auth_time_tolerance"}},
		{"bad source name", "version: 1\nsources:\n  Main: {file: a.h264, fps: 15}\n", []string{"sources:", `"Main"`}},
		{"source without file or dir", "version: 1\nsources:\n  s: {fps: 15}\n", []string{"sources.s", "either file or dir"}},
		{"source with both file and dir", "version: 1\nsources:\n  s: {file: a.h264, dir: photos, fps: 15}\n", []string{"sources.s", "mutually exclusive"}},
		{"source file with interval", "version: 1\nsources:\n  s: {file: a.h264, fps: 15, interval: 5s}\n", []string{"sources.s.interval", "only valid with dir"}},
		{"source file with order", "version: 1\nsources:\n  s: {file: a.h264, fps: 15, order: random}\n", []string{"sources.s.order", "only valid with dir"}},
		{"source dir with snapshot", "version: 1\nsources:\n  s: {dir: photos, snapshot: a.jpg}\n", []string{"sources.s.snapshot", "cannot be set with dir"}},
		{"source dir with negative interval", "version: 1\nsources:\n  s: {dir: photos, interval: -1s}\n", []string{"sources.s.interval", "must be positive"}},
		{"source dir with negative fps", "version: 1\nsources:\n  s: {dir: photos, fps: -1}\n", []string{"sources.s.fps", "must be positive"}},
		{"source dir with invalid order", "version: 1\nsources:\n  s: {dir: photos, order: reverse}\n", []string{"sources.s.order", `"reverse"`}},
		{"source without fps", "version: 1\nsources:\n  s: {file: a.h264}\n", []string{"sources.s.fps"}},
		{"unknown default source", "version: 1\ndefaults: {source: nope}\n", []string{"defaults.source", `"nope"`}},
		{"unknown camera source", base + "cameras:\n  - name: a\n    source: nope\n", []string{`camera "a"`, `unknown source "nope"`}},
		{"no source", "version: 1\nsources:\n  s: {file: a.h264, fps: 1}\ncameras:\n  - name: a\n", []string{"no source specified"}},
		{"empty name", base + "cameras:\n  - source: default\n", []string{"name must not be empty"}},
		{"upper-case name", base + "cameras:\n  - name: Gate\n", []string{"must match"}},
		{"leading hyphen", base + "cameras:\n  - name: -gate\n", []string{"must match"}},
		{"name too long", base + "cameras:\n  - name: " + strings.Repeat("a", 64) + "\n", []string{"longer than 63"}},
		{"expanded name too long", base + "cameras:\n  - name: " + strings.Repeat("a", 61) + "\n    count: 2\n", []string{"longer than 63"}},
		{"duplicate name", base + "cameras:\n  - name: a\n  - name: a\n", []string{"duplicate camera name", `"a"`}},
		{"duplicate after expansion", base + "cameras:\n  - name: gate-02\n  - name: gate\n    count: 3\n", []string{"duplicate camera name", `"gate-02"`}},
		{"zero count", base + "cameras:\n  - name: a\n    count: 0\n", []string{"count must be between 1"}},
		{"negative count", base + "cameras:\n  - name: a\n    count: -3\n", []string{"count must be between 1"}},
		{"huge count", base + "cameras:\n  - name: a\n    count: 1000000\n", []string{"count must be between 1"}},
		{"ip with count", base + ipMode + "cameras:\n  - name: a\n    count: 2\n    ip: 172.30.1.5\n", []string{"ip cannot be combined with count"}},
		{"invalid ip", base + ipMode + "cameras:\n  - name: a\n    ip: 172.30.1.300\n", []string{`invalid ip "172.30.1.300"`}},
		{"invalid ip in path mode", base + "cameras:\n  - name: a\n    ip: nope\n", []string{`invalid ip "nope"`}},
		{"ip outside pool", base + ipMode + "cameras:\n  - name: a\n    ip: 172.30.2.1\n", []string{"outside the pool"}},
		{"duplicate ip", base + ipMode + "cameras:\n  - name: a\n    ip: 172.30.1.9\n  - name: b\n    ip: 172.30.1.9\n", []string{"duplicate camera IP", `"a" and "b"`}},
		{"auth without user", "version: 1\nsources:\n  s: {file: a.h264, fps: 1}\ndefaults:\n  source: s\n  auth: none\ncameras:\n  - name: a\n    auth: {password: p}\n", []string{"auth: user must not be empty"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.doc))
			if tt.want == nil {
				if err != nil {
					t.Fatalf("Parse() error = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Parse() error = nil, want %q", tt.want)
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("Parse() error = %q, want it to contain %q", err, w)
				}
			}
		})
	}
}

func TestParseAPIPortConflict(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want string // empty: no error
	}{
		{"path: same as onvif_port", "api: {listen: \":8080\"}\n", "conflicts with network.path.onvif_port"},
		{"path: same as rtsp_port on any address", "api: {listen: 0.0.0.0:8554}\n", "conflicts with network.path.rtsp_port"},
		{"path: hostname vs any listen_host", "api: {listen: localhost:8080}\n", "conflicts with network.path.onvif_port"},
		{"path: same host", "api: {listen: 127.0.0.1:8080}\nnetwork: {path: {listen_host: 127.0.0.1}}\n", "conflicts with network.path.onvif_port"},
		{"path: different hosts", "api: {listen: 127.0.0.2:8080}\nnetwork: {path: {listen_host: 127.0.0.1}}\n", ""},
		{"path: ip-mode ports are irrelevant", "api: {listen: \":80\"}\n", ""},
		{"ip: any address on onvif port", "api: {listen: \":80\"}\nnetwork: {mode: ip}\n", "conflicts with onvif.port"},
		{"ip: pool address on rtsp port", "api: {listen: 172.30.1.9:554}\nnetwork: {mode: ip}\n", "conflicts with rtsp.port"},
		{"ip: own address outside pool", "api: {listen: 172.30.0.10:80}\nnetwork: {mode: ip}\n", ""},
		{"ip: path ports are irrelevant", "api: {listen: \":8080\"}\nnetwork: {mode: ip}\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(base + tt.doc))
			checkErr(t, err, tt.want)
		})
	}
}

func TestParseReportsDefaultSourceOnce(t *testing.T) {
	const srcs = "version: 1\nsources:\n  s: {file: a.h264, fps: 1}\n"
	tests := []struct {
		name string
		doc  string
		want []string // each must appear exactly once
		nots []string // must not appear
	}{
		{
			"unknown defaults.source inherited by 100 cameras",
			srcs + "defaults: {source: nope}\ncameras:\n  - name: gate\n    count: 100\n  - name: x\n",
			[]string{`defaults.source: unknown source "nope"`},
			[]string{`camera "gate-01"`, `camera "x"`},
		},
		{
			"own unknown source still reported per camera",
			srcs + "defaults: {source: nope}\ncameras:\n  - name: a\n    source: bad\n",
			[]string{`defaults.source: unknown source "nope"`, `camera "a": unknown source "bad"`},
			nil,
		},
		{
			"own valid source with bad defaults",
			srcs + "defaults: {source: nope}\ncameras:\n  - name: a\n    source: s\n",
			[]string{`defaults.source: unknown source "nope"`},
			[]string{`camera "a"`},
		},
		{
			"missing source summarized",
			srcs + "cameras:\n  - name: gate\n    count: 3\n  - name: x\n  - name: y\n    source: s\n",
			[]string{"4 camera(s) have no source specified"},
			[]string{`camera "gate-01"`, `camera "x"`, `camera "y"`},
		},
		{
			"empty defaults.source",
			srcs + "defaults: {source: \"\"}\ncameras:\n  - name: a\n",
			[]string{"defaults.source: must not be empty", "1 camera(s) have no source specified"},
			[]string{`camera "a"`},
		},
		{
			"own empty source reported per camera",
			srcs + "defaults: {source: s}\ncameras:\n  - name: a\n    source: \"\"\n",
			[]string{`camera "a": no source specified`},
			[]string{"camera(s)"},
		},
		{
			"unknown defaults.source without cameras",
			srcs + "defaults: {source: nope}\n",
			[]string{`defaults.source: unknown source "nope"`},
			nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.doc))
			if err == nil {
				t.Fatal("Parse() error = nil")
			}
			msg := err.Error()
			for _, w := range tt.want {
				if n := strings.Count(msg, w); n != 1 {
					t.Errorf("%q appears %d times in error:\n%s", w, n, msg)
				}
			}
			for _, w := range tt.nots {
				if strings.Contains(msg, w) {
					t.Errorf("error unexpectedly contains %q:\n%s", w, msg)
				}
			}
		})
	}
}

func TestParseReportsAllErrors(t *testing.T) {
	doc := base + `network: {mode: ip}
cameras:
  - name: Bad
  - name: a
    source: nope
  - name: b
    ip: 10.0.0.1
`
	_, err := Parse([]byte(doc))
	if err == nil {
		t.Fatal("Parse() error = nil")
	}
	for _, w := range []string{`"Bad"`, `unknown source "nope"`, "outside the pool"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q does not contain %q", err, w)
		}
	}
}

func TestParseIPChecksOnlyInIPMode(t *testing.T) {
	// In path mode fixed IPs are not used, so pool membership and
	// uniqueness are not enforced (the syntax still is, see TestParseErrors).
	doc := base + "cameras:\n  - name: a\n    ip: 10.0.0.1\n  - name: b\n    ip: 10.0.0.1\n"
	if _, err := Parse([]byte(doc)); err != nil {
		t.Errorf("Parse() error = %v, want nil", err)
	}
}

func TestParseIPv4MappedAddress(t *testing.T) {
	cfg, err := Parse([]byte(base + ipMode + "cameras:\n  - name: a\n    ip: \"::ffff:172.30.1.7\"\n"))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	cams, err := cfg.ResolveCameras()
	if err != nil {
		t.Fatal(err)
	}
	if want := netip.MustParseAddr("172.30.1.7"); cams[0].IP != want {
		t.Errorf("ip = %v, want %v", cams[0].IP, want)
	}
}

func TestDuplicateNameIsWrapped(t *testing.T) {
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Cameras = []CameraSpec{{Name: "a"}, {Name: "a"}}
	if _, err := cfg.ResolveCameras(); !errors.Is(err, ErrDuplicateName) {
		t.Errorf("ResolveCameras() error = %v, want ErrDuplicateName", err)
	}
}

func ptr[T any](v T) *T { return &v }
