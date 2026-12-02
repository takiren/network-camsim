package config

import (
	"reflect"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

var trickyStrings = []string{
	"plain", ".inf", "-.Inf", "+.INF", ".NaN", ".nan", "null", "Null", "~", "", "123", "0x1f", "1e3", "yes", "no", "true", "off",
	"a: b", "- x", "#c", "x #c", "'q'", `"dq"`, "multi\nline", "trailing\n", "  lead", "trail ", "\t", "日本語", "{a}", "[a]", "&a", "*a", "!t", "%p", "@x", "`x", "|", ">",
}

func TestMarshalKeepsStrings(t *testing.T) {
	for _, s := range trickyStrings {
		p := s
		in := []CameraSpec{{Name: "x", IP: s, CameraSettings: CameraSettings{
			Source: &p,
			Auth:   &AuthSpec{User: &p, Password: &p},
			Device: &DeviceSpec{Model: &p},
		}}}
		b, err := Marshal(in)
		if err != nil {
			t.Errorf("%q: %v", s, err)
			continue
		}
		var back []CameraSpec
		if err := yaml.UnmarshalWithOptions(b, &back, yaml.DisallowUnknownField()); err != nil {
			t.Errorf("%q: decode %s: %v", s, b, err)
			continue
		}
		c := back[0]
		if c.IP != s || *c.Source != s || *c.Auth.User != s || *c.Auth.Password != s || *c.Device.Model != s {
			t.Errorf("%q: read back as %q/%q/%q/%q/%q from\n%s", s, c.IP, *c.Source, *c.Auth.User, *c.Auth.Password, *c.Device.Model, b)
		}
	}
}

func TestMarshalConfigRoundTrip(t *testing.T) {
	cfg, err := Parse([]byte(`version: 1
sources: {default: {file: /a.h264, fps: 15}}
defaults:
  source: default
  auth: {user: admin, password: ".inf"}
cameras:
  - name: gate
    auth: none
    faults:
      steps:
        - after: 1s
          offline: {}
`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse(b)
	if err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if *back.Defaults.Auth.Password != ".inf" || !back.Cameras[0].Auth.Disabled || back.ONVIF != cfg.ONVIF {
		t.Errorf("read back %+v from\n%s", back, b)
	}
	if f := back.Cameras[0].Faults; f == nil || len(f.Steps) != 1 || f.Steps[0].Offline == nil {
		t.Errorf("faults = %+v\n%s", f, b)
	}
}

// TestMarshalFaultsRoundTrip checks that every fault kind survives
// Marshal → Parse, including values the old raw-YAML placeholder broke on
// (block scalars such as "reason: |" lost their indentation when the raw
// bytes were embedded again).
func TestMarshalFaultsRoundTrip(t *testing.T) {
	src := `version: 1
sources: {default: {file: /a.h264, fps: 15}}
defaults:
  source: default
  faults:
    steps:
      - after: 0s
        freeze: {}
        for: 5s
cameras:
  - name: gate
    count: 2
  - name: back-door
    faults:
      loop: true
      steps:
        - after: 1s
          offline: {mode: blackhole}
          disconnect: {}
          loss: {rate: 0.25, burst: 3}
          delay: {base: 100ms, jitter: 20ms}
          idr_only: {}
          ts_jump: {offset: 1h}
          for: 30s
        - after: 40s
          rtsp_error: {method: DESCRIBE, status: 503}
          auth_fail: {}
          onvif_error:
            actions: [GetProfiles, GetStreamUri]
            reason: |
              multi
              line: reason
          onvif_delay: {actions: [GetSnapshotUri], delay: 2s}
          clock_skew: {offset: -1h30m}
          for: 10s
        - after: 55s
          freeze:
          for: 5s
`
	cfg, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse(b)
	if err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if !reflect.DeepEqual(back.Defaults.Faults, cfg.Defaults.Faults) {
		t.Errorf("defaults.faults = %+v, want %+v\n%s", back.Defaults.Faults, cfg.Defaults.Faults, b)
	}
	for i := range cfg.Cameras {
		if !reflect.DeepEqual(back.Cameras[i].Faults, cfg.Cameras[i].Faults) {
			t.Errorf("cameras[%d].faults = %+v, want %+v\n%s", i, back.Cameras[i].Faults, cfg.Cameras[i].Faults, b)
		}
	}
	if got := back.Cameras[1].Faults.Steps[1].ONVIFError.Reason; got != "multi\nline: reason\n" {
		t.Errorf("onvif_error.reason = %q\n%s", got, b)
	}
	if back.Cameras[1].Faults.Steps[2].Freeze == nil {
		t.Errorf("freeze written as null was lost\n%s", b)
	}

	// The same specs sent to the Control API (add -f) as a list.
	b, err = Marshal(cfg.Cameras)
	if err != nil {
		t.Fatal(err)
	}
	var specs []CameraSpec
	if err := yaml.UnmarshalWithOptions(b, &specs, yaml.DisallowUnknownField()); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if !reflect.DeepEqual(specs[1].Faults, cfg.Cameras[1].Faults) {
		t.Errorf("specs[1].faults = %+v, want %+v\n%s", specs[1].Faults, cfg.Cameras[1].Faults, b)
	}
}

func TestParseRejectsInvalidFaults(t *testing.T) {
	for _, tc := range []struct{ name, faults, want string }{
		{"unknown kind", "{steps: [{after: 1s, bogus: {}}]}", "bogus"},
		{"bad rate", "{steps: [{after: 1s, loss: {rate: 2}}]}", "rate"},
		{"empty step", "{steps: [{after: 1s}]}", "no fault"},
		{"loop without for", "{loop: true, steps: [{after: 1s, freeze: {}}]}", "for is required"},
	} {
		for _, where := range []string{"defaults", "camera"} {
			src := "version: 1\nsources: {default: {file: /a.h264, fps: 15}}\ndefaults:\n  source: default\n"
			if where == "defaults" {
				src += "  faults: " + tc.faults + "\ncameras: [{name: a}]\n"
			} else {
				src += "cameras:\n  - name: a\n    faults: " + tc.faults + "\n"
			}
			_, err := Parse([]byte(src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s in %s: err = %v, want %q", tc.name, where, err, tc.want)
			}
		}
	}
}
