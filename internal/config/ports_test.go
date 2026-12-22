package config

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const portMode = "network: {mode: port, port: {onvif_ports: 18001-18010}}\n"

func TestParsePortRange(t *testing.T) {
	for s, want := range map[string]PortRange{
		"18001-18999": {18001, 18999},
		"1 - 65535":   {1, 65535},
		"18001":       {18001, 18001},
	} {
		if got, err := ParsePortRange(s); err != nil || got != want {
			t.Errorf("ParsePortRange(%q) = %v, %v, want %v", s, got, err, want)
		}
	}
	for s, want := range map[string]string{
		"":            "want FIRST-LAST",
		"a-b":         "want FIRST-LAST",
		"18001-":      "want FIRST-LAST",
		"0-10":        "want FIRST-LAST",
		"1-65536":     "want FIRST-LAST",
		"1-2-3":       "want FIRST-LAST",
		"18001:18999": "want FIRST-LAST",
		"18999-18001": "did you mean 18001-18999?",
	} {
		_, err := ParsePortRange(s)
		checkErr(t, err, want)
	}
}

func portsOf(cams []ResolvedCamera) []int {
	var out []int
	for _, c := range cams {
		out = append(out, c.ONVIFPort)
	}
	return out
}

func TestPortModeAssignment(t *testing.T) {
	cfg, err := Parse([]byte(base + portMode + `cameras:
  - {name: gate, count: 3}
  - {name: lobby, count: 2, onvif_port: 18002}
  - {name: side, onvif_port: 18001}
  - {name: back}
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []int{18004, 18005, 18006, 18002, 18003, 18001, 18007}
	for range 3 { // always the same
		cams, err := cfg.ResolveCameras()
		if err != nil {
			t.Fatal(err)
		}
		if got := portsOf(cams); !slices.Equal(got, want) {
			t.Fatalf("ports = %v, want %v", got, want)
		}
	}
}

func TestPortModeErrors(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want string // empty: valid
	}{
		{"defaults", "network: {mode: port}\ncameras: [{name: a, count: 999}]\n", ""},
		{"default range too small", "network: {mode: port}\ncameras: [{name: a, count: 1000}]\n", "widen the range by at least 1 port"},
		{"bad range", "network: {mode: port, port: {onvif_ports: 18001..18010}}\ncameras: [{name: a, onvif_port: 1}]\n", "network.port.onvif_ports: invalid port range"},
		{"range full", portMode + "cameras: [{name: a, count: 8}, {name: b, count: 2, onvif_port: 18003}]\n", ""},
		{"range too small", portMode + "cameras: [{name: a, count: 10}, {name: b, count: 2, onvif_port: 18003}]\n",
			"18001-18010 has 10 port(s), 2 of them taken, but 10 more camera(s) need one: widen the range by at least 2 port(s)"},
		{"fixed below range", portMode + "cameras: [{name: a, onvif_port: 18000}]\n", "onvif_port 18000 is outside network.port.onvif_ports 18001-18010"},
		{"fixed zero", portMode + "cameras: [{name: a, onvif_port: 0}]\n", "onvif_port 0 is outside"},
		{"fixed block past the end", portMode + "cameras: [{name: a, count: 3, onvif_port: 18009}]\n", "onvif_port 18009 with count 3 needs ports 18009-18011"},
		{"fixed block at the end", portMode + "cameras: [{name: a, count: 2, onvif_port: 18009}]\n", ""},
		{"duplicate", portMode + "cameras: [{name: a, onvif_port: 18003}, {name: b, onvif_port: 18003}]\n", `duplicate camera ONVIF port: 18003 is used by both "a" and "b"`},
		{"overlapping blocks", portMode + "cameras: [{name: a, count: 4, onvif_port: 18001}, {name: b, count: 4, onvif_port: 18002}]\n",
			`18002 is used by both "a-02" and "b-01" (and 2 more)`},
		{"rtsp_port in range", "network: {mode: port, path: {rtsp_port: 18500}}\n", "network.path.rtsp_port: 18500 is inside network.port.onvif_ports 18001-18999"},
		{"api in range", "api: {listen: \":18500\"}\nnetwork: {mode: port}\n", "api.listen: port 18500 is inside network.port.onvif_ports 18001-18999"},
		{"api in range on another address", "api: {listen: 127.0.0.2:18500}\nnetwork: {mode: port, path: {listen_host: 127.0.0.1}}\n", ""},
		{"api on rtsp_port", "api: {listen: \":8554\"}\nnetwork: {mode: port}\n", "conflicts with network.path.rtsp_port"},
		{"path.onvif_port is unused", "api: {listen: \":8080\"}\nnetwork: {mode: port, path: {rtsp_port: 8081, onvif_port: 8081}}\n", ""},
		{"path mode ignores onvif_port and the range",
			"network: {mode: path, port: {onvif_ports: x}}\ncameras: [{name: a, onvif_port: 1}, {name: b, count: 2, onvif_port: 1}]\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(base + tt.doc))
			checkErr(t, err, tt.want)
			if err != nil && strings.Contains(err.Error(), "\n") {
				t.Errorf("one mistake, several errors:\n%v", err)
			}
		})
	}
}

func TestAssignONVIFPortsKeepsRunningCameras(t *testing.T) {
	cfg := &Config{Network: Network{Mode: ModePort, Port: PortNetwork{ONVIFPorts: "10-13"}}}
	cams := []ResolvedCamera{{Name: "a", ONVIFPort: 11}, {Name: "b"}, {Name: "c", ONVIFPort: 10}, {Name: "d"}}
	if err := cfg.AssignONVIFPorts(cams); err != nil {
		t.Fatal(err)
	}
	if got, want := portsOf(cams), []int{11, 12, 10, 13}; !slices.Equal(got, want) {
		t.Errorf("ports = %v, want %v", got, want)
	}
	cams = append(cams, ResolvedCamera{Name: "e"})
	if err := cfg.AssignONVIFPorts(cams); !errors.Is(err, ErrNoFreePort) || cams[4].ONVIFPort != 0 {
		t.Errorf("full range: error = %v, port %d", err, cams[4].ONVIFPort)
	}
}

func TestMarshalPortMode(t *testing.T) {
	cfg, err := Parse([]byte(base + portMode + "cameras: [{name: a, count: 2, onvif_port: 18004}, {name: b}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := Marshal(*cfg)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse(data)
	if err != nil {
		t.Fatalf("%v\n%s", err, data)
	}
	if back.Network != cfg.Network || *back.Cameras[0].ONVIFPort != 18004 || back.Cameras[1].ONVIFPort != nil {
		t.Errorf("round trip:\n%s", data)
	}
}
