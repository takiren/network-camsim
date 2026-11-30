package config

import (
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
	var f struct {
		Steps []map[string]any `yaml:"steps"`
	}
	if err := back.Cameras[0].Faults.Decode(&f); err != nil || len(f.Steps) != 1 {
		t.Errorf("faults = %+v, %v\n%s", f, err, b)
	}
}
