package config

import (
	"errors"
	"net/netip"
	"reflect"
	"testing"

	"github.com/goccy/go-yaml"
)

func TestMergeSettings(t *testing.T) {
	faultsA := &Faults{raw: []byte("loop: true\n")}
	faultsB := &Faults{raw: []byte("steps: []\n")}
	tests := []struct {
		name     string
		def, cam CameraSettings
		want     CameraSettings
	}{
		{"both empty", CameraSettings{}, CameraSettings{}, CameraSettings{}},
		{
			"inherit everything",
			CameraSettings{Source: ptr("s"), Auth: &AuthSpec{User: ptr("u"), Password: ptr("p")}, Device: &DeviceSpec{Model: ptr("m")}, Faults: faultsA},
			CameraSettings{},
			CameraSettings{Source: ptr("s"), Auth: &AuthSpec{User: ptr("u"), Password: ptr("p")}, Device: &DeviceSpec{Model: ptr("m")}, Faults: faultsA},
		},
		{
			"camera source wins",
			CameraSettings{Source: ptr("a")}, CameraSettings{Source: ptr("b")},
			CameraSettings{Source: ptr("b")},
		},
		{
			"auth merged field by field",
			CameraSettings{Auth: &AuthSpec{User: ptr("admin"), Password: ptr("admin")}},
			CameraSettings{Auth: &AuthSpec{Password: ptr("gatepass")}},
			CameraSettings{Auth: &AuthSpec{User: ptr("admin"), Password: ptr("gatepass")}},
		},
		{
			"auth none disables",
			CameraSettings{Auth: &AuthSpec{User: ptr("admin"), Password: ptr("admin")}},
			CameraSettings{Auth: &AuthSpec{Disabled: true}},
			CameraSettings{Auth: &AuthSpec{Disabled: true}},
		},
		{
			"camera auth over defaults none",
			CameraSettings{Auth: &AuthSpec{Disabled: true}},
			CameraSettings{Auth: &AuthSpec{User: ptr("u")}},
			CameraSettings{Auth: &AuthSpec{User: ptr("u")}},
		},
		{
			"empty-string override is kept",
			CameraSettings{Auth: &AuthSpec{User: ptr("u"), Password: ptr("p")}},
			CameraSettings{Auth: &AuthSpec{Password: ptr("")}},
			CameraSettings{Auth: &AuthSpec{User: ptr("u"), Password: ptr("")}},
		},
		{
			"device merged field by field",
			CameraSettings{Device: &DeviceSpec{Manufacturer: ptr("Acme"), Model: ptr("X1"), Firmware: ptr("1.0")}},
			CameraSettings{Device: &DeviceSpec{Model: ptr("X2"), Serial: ptr("SN1")}},
			CameraSettings{Device: &DeviceSpec{Manufacturer: ptr("Acme"), Model: ptr("X2"), Firmware: ptr("1.0"), Serial: ptr("SN1")}},
		},
		{
			"device only on camera",
			CameraSettings{}, CameraSettings{Device: &DeviceSpec{Model: ptr("X2")}},
			CameraSettings{Device: &DeviceSpec{Model: ptr("X2")}},
		},
		{
			"faults replaced as a whole",
			CameraSettings{Faults: faultsA}, CameraSettings{Faults: faultsB},
			CameraSettings{Faults: faultsB},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mergeSettings(tt.def, tt.cam); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("mergeSettings() = %s, want %s", dump(t, got), dump(t, tt.want))
			}
		})
	}
}

func TestResolveCamera(t *testing.T) {
	cfg := &Config{
		Network: Network{Mode: ModeIP, IP: IPNetwork{Pool: "172.30.1.0/24"}},
		Sources: map[string]Source{"main": {File: "a.h264", FPS: 15}, "alt": {File: "b.h264", FPS: 5}},
		Defaults: CameraSettings{
			Source: ptr("main"),
			Auth:   &AuthSpec{User: ptr("admin"), Password: ptr("admin")},
			Device: &DeviceSpec{Manufacturer: ptr("Acme")},
		},
	}
	tests := []struct {
		name    string
		cam     string
		spec    CameraSpec
		want    ResolvedCamera
		wantErr string
	}{
		{
			name: "defaults only",
			cam:  "cam-01",
			want: ResolvedCamera{
				Name: "cam-01", Source: "main",
				Auth:   Auth{Enabled: true, User: "admin", Password: "admin"},
				Device: Device{Manufacturer: "Acme", Model: DefaultModel, Firmware: DefaultFirmware, Serial: SerialNumber("cam-01"), HardwareID: HardwareID("cam-01")},
			},
		},
		{
			name: "name argument wins over spec name and count",
			cam:  "gate-11",
			spec: CameraSpec{Name: "gate", Count: ptr(10), IP: "172.30.1.11", CameraSettings: CameraSettings{
				Source: ptr("alt"),
				Auth:   &AuthSpec{Disabled: true},
				Device: &DeviceSpec{Serial: ptr("SN-1"), HardwareID: ptr("")},
			}},
			want: ResolvedCamera{
				Name: "gate-11", Source: "alt", IP: netip.MustParseAddr("172.30.1.11"),
				Device: Device{Manufacturer: "Acme", Model: DefaultModel, Firmware: DefaultFirmware, Serial: "SN-1", HardwareID: HardwareID("gate-11")},
			},
		},
		{name: "invalid name", cam: "Gate", wantErr: "must match"},
		{name: "unknown source", cam: "a", spec: CameraSpec{CameraSettings: CameraSettings{Source: ptr("nope")}}, wantErr: `unknown source "nope"`},
		{name: "empty source", cam: "a", spec: CameraSpec{CameraSettings: CameraSettings{Source: ptr("")}}, wantErr: "no source specified"},
		{name: "empty user", cam: "a", spec: CameraSpec{CameraSettings: CameraSettings{Auth: &AuthSpec{User: ptr("")}}}, wantErr: "user must not be empty"},
		{name: "ip outside pool", cam: "a", spec: CameraSpec{IP: "172.30.2.1"}, wantErr: "outside the pool"},
		{name: "ip family mismatch", cam: "a", spec: CameraSpec{IP: "fd00::1"}, wantErr: "outside the pool"},
		{name: "ip with zone", cam: "a", spec: CameraSpec{IP: "fe80::1%eth0"}, wantErr: "zones are not allowed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.ResolveCamera(tt.cam, tt.spec)
			checkErr(t, err, tt.wantErr)
			if tt.wantErr == "" && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ResolveCamera() =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}

func TestResolveCameraNoAuthConfigured(t *testing.T) {
	cfg := &Config{Sources: map[string]Source{"s": {}}, Defaults: CameraSettings{Source: ptr("s")}}
	got, err := cfg.ResolveCamera("a", CameraSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Auth != (Auth{}) {
		t.Errorf("auth = %+v, want disabled", got.Auth)
	}
}

// TestRuntimeAdd exercises the flow the CLI "add" / Control API use:
// NextNames -> ResolveCamera -> ValidateCameras against existing cameras.
func TestRuntimeAdd(t *testing.T) {
	cfg, err := Parse([]byte(base + ipMode + `cameras:
  - name: gate
    count: 10
  - name: fixed
    ip: 172.30.1.50
`))
	if err != nil {
		t.Fatal(err)
	}
	existing, err := cfg.ResolveCameras()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range existing {
		names = append(names, c.Name)
	}

	newNames, err := NextNames(names, "gate", 10)
	if err != nil {
		t.Fatal(err)
	}
	if newNames[0] != "gate-11" || newNames[9] != "gate-20" {
		t.Fatalf("NextNames() = %v, want gate-11..gate-20", newNames)
	}
	all := existing
	for _, n := range newNames {
		cam, err := cfg.ResolveCamera(n, CameraSpec{})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, cam)
	}
	if err := cfg.ValidateCameras(all); err != nil {
		t.Errorf("ValidateCameras() error = %v", err)
	}

	tests := []struct {
		name string
		spec CameraSpec
		want error
	}{
		{"duplicate name", CameraSpec{Name: "gate-03"}, ErrDuplicateName},
		{"duplicate ip", CameraSpec{Name: "other", IP: "172.30.1.50"}, ErrDuplicateIP},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cam, err := cfg.ResolveCamera(tt.spec.Name, tt.spec)
			if err != nil {
				t.Fatal(err)
			}
			err = cfg.ValidateCameras(append(existing[:len(existing):len(existing)], cam))
			if !errors.Is(err, tt.want) {
				t.Errorf("ValidateCameras() error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestValidateCamerasIgnoresIPsOutsideIPMode(t *testing.T) {
	ip := netip.MustParseAddr("10.0.0.1")
	cams := []ResolvedCamera{{Name: "a", IP: ip}, {Name: "b", IP: ip}}
	cfg := &Config{Network: Network{Mode: ModePath}}
	if err := cfg.ValidateCameras(cams); err != nil {
		t.Errorf("path mode: ValidateCameras() error = %v, want nil", err)
	}
	cfg.Network.Mode = ModeIP
	if err := cfg.ValidateCameras(cams); !errors.Is(err, ErrDuplicateIP) {
		t.Errorf("ip mode: ValidateCameras() error = %v, want ErrDuplicateIP", err)
	}
}

func TestAuthSpecMarshalRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		in   AuthSpec
		want string
	}{
		{"none", AuthSpec{Disabled: true}, "none\n"},
		{"credentials", AuthSpec{User: ptr("u"), Password: ptr("p")}, "user: u\npassword: p\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := yaml.Marshal(tt.in)
			if err != nil {
				t.Fatal(err)
			}
			if string(out) != tt.want {
				t.Errorf("Marshal() = %q, want %q", out, tt.want)
			}
			var back AuthSpec
			if err := yaml.Unmarshal(out, &back); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(back, tt.in) {
				t.Errorf("round trip = %+v, want %+v", back, tt.in)
			}
		})
	}
}

func TestFaultsDecodeEmpty(t *testing.T) {
	var f Faults
	v := map[string]any{"keep": 1}
	if err := f.Decode(&v); err != nil {
		t.Fatal(err)
	}
	if v["keep"] != 1 {
		t.Errorf("Decode on empty Faults modified the target: %v", v)
	}
}

func dump(t *testing.T, v any) string {
	t.Helper()
	b, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
