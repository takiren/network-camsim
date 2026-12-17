package fault

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
)

const designYAML = `
loop: true
steps:
  - after: 60s
    offline: { mode: refuse }
    for: 30s
  - after: 120s
    loss: { rate: 0.05 }
    for: 60s
`

func TestScenarioYAMLDesignExample(t *testing.T) {
	var sc Scenario
	if err := yaml.UnmarshalWithOptions([]byte(designYAML), &sc, yaml.Strict()); err != nil {
		t.Fatal(err)
	}
	want := Scenario{
		Loop: true,
		Steps: []Step{
			{After: Duration(60 * time.Second), Set: Set{Offline: &Offline{Mode: OfflineRefuse}}, For: Duration(30 * time.Second)},
			{After: Duration(120 * time.Second), Set: Set{Loss: &Loss{Rate: 0.05}}, For: Duration(60 * time.Second)},
		},
	}
	if !reflect.DeepEqual(sc, want) {
		t.Fatalf("got %+v\nwant %+v", sc, want)
	}
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestScenarioYAMLEmptyFault(t *testing.T) {
	// From design 10.1: "offline: {}" and "faults: {}".
	var sc Scenario
	src := "steps:\n  - after: 60s\n    offline: {}\n    for: 30s\n"
	if err := yaml.Unmarshal([]byte(src), &sc); err != nil {
		t.Fatal(err)
	}
	if len(sc.Steps) != 1 || sc.Steps[0].Offline == nil || sc.Steps[0].Offline.EffectiveMode() != OfflineRefuse {
		t.Fatalf("got %+v", sc)
	}
	var empty Scenario
	if err := yaml.Unmarshal([]byte("{}"), &empty); err != nil {
		t.Fatal(err)
	}
	if !empty.IsEmpty() || empty.Validate() != nil {
		t.Fatalf("got %+v", empty)
	}
}

func TestScenarioYAMLUnknownKeyStrict(t *testing.T) {
	var sc Scenario
	src := "steps:\n  - after: 1s\n    bogus: {}\n"
	if err := yaml.UnmarshalWithOptions([]byte(src), &sc, yaml.Strict()); err == nil {
		t.Fatal("want error for unknown key")
	}
}

func TestScenarioYAMLBadDuration(t *testing.T) {
	var sc Scenario
	if err := yaml.Unmarshal([]byte("steps:\n  - after: soon\n    freeze: {}\n"), &sc); err == nil {
		t.Fatal("want error")
	}
}

func fullSet() Set {
	return Set{
		Offline:    &Offline{Mode: OfflineBlackhole},
		Disconnect: &Disconnect{},
		Freeze:     &Freeze{},
		Loss:       &Loss{Rate: 0.1, Burst: 3},
		Delay:      &Delay{Base: Duration(100 * time.Millisecond), Jitter: Duration(20 * time.Millisecond)},
		IDROnly:    &IDROnly{},
		TSJump:     &TSJump{Offset: Duration(-5 * time.Second)},
		RTSPError:  &RTSPError{Method: "DESCRIBE", Status: 503},
		AuthFail:   &AuthFail{},
		ONVIFError: &ONVIFError{Actions: []string{"GetProfiles"}, Reason: "boom"},
		ONVIFDelay: &ONVIFDelay{Actions: []string{"GetStreamUri"}, Delay: Duration(2 * time.Second)},
		ClockSkew:  &ClockSkew{Offset: Duration(90 * time.Second)},
	}
}

func TestRoundTrip(t *testing.T) {
	sc := Scenario{Loop: true, Steps: []Step{
		{After: Duration(time.Second), Set: fullSet(), For: Duration(time.Minute)},
		{After: 0, Set: Set{Freeze: &Freeze{}}, For: Duration(time.Second)},
	}}
	in := Injection{Set: fullSet(), For: Duration(30 * time.Second)}

	for _, c := range []struct {
		name string
		v    any
		ptr  func() any
	}{
		{"scenario", sc, func() any { return new(Scenario) }},
		{"injection", in, func() any { return new(Injection) }},
	} {
		t.Run(c.name+"/json", func(t *testing.T) {
			b, err := json.Marshal(c.v)
			if err != nil {
				t.Fatal(err)
			}
			got := c.ptr()
			if err := json.Unmarshal(b, got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(reflect.ValueOf(got).Elem().Interface(), c.v) {
				t.Fatalf("round trip mismatch: %s", b)
			}
		})
		t.Run(c.name+"/yaml", func(t *testing.T) {
			b, err := yaml.Marshal(c.v)
			if err != nil {
				t.Fatal(err)
			}
			got := c.ptr()
			if err := yaml.UnmarshalWithOptions(b, got, yaml.Strict()); err != nil {
				t.Fatalf("%v\n%s", err, b)
			}
			if !reflect.DeepEqual(reflect.ValueOf(got).Elem().Interface(), c.v) {
				t.Fatalf("round trip mismatch:\n%s", b)
			}
		})
	}
}

func TestInjectionJSONShape(t *testing.T) {
	// The control API carries injections as flat JSON objects.
	var in Injection
	src := `{"loss":{"rate":0.05,"burst":2},"rtsp_error":{"method":"DESCRIBE","status":503},"for":"25s"}`
	if err := json.Unmarshal([]byte(src), &in); err != nil {
		t.Fatal(err)
	}
	want := Injection{
		Set: Set{Loss: &Loss{Rate: 0.05, Burst: 2}, RTSPError: &RTSPError{Method: "DESCRIBE", Status: 503}},
		For: Duration(25 * time.Second),
	}
	if !reflect.DeepEqual(in, want) {
		t.Fatalf("got %+v", in)
	}
	b, err := json.Marshal(Injection{Set: Set{Freeze: &Freeze{}}})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"freeze":{}}` {
		t.Fatalf("got %s", b)
	}
}

func TestYAMLMarshalDurationsAsStrings(t *testing.T) {
	b, err := yaml.Marshal(Step{After: Duration(90 * time.Second), Set: Set{Freeze: &Freeze{}}, For: Duration(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, "after: 1m30s") || !strings.Contains(s, "for: 1s") || !strings.Contains(s, "freeze: {}") {
		t.Fatalf("got:\n%s", s)
	}
}

func TestValidate(t *testing.T) {
	sec := Duration(time.Second)
	bad := []struct {
		name string
		err  error
	}{
		{"bad offline mode", (&Injection{Set: Set{Offline: &Offline{Mode: "nope"}}}).Validate()},
		{"loss rate", (&Injection{Set: Set{Loss: &Loss{Rate: 1.5}}}).Validate()},
		{"loss burst", (&Injection{Set: Set{Loss: &Loss{Rate: 0.1, Burst: -1}}}).Validate()},
		{"delay negative", (&Injection{Set: Set{Delay: &Delay{Base: -sec}}}).Validate()},
		{"rtsp status", (&Injection{Set: Set{RTSPError: &RTSPError{Status: 42}}}).Validate()},
		{"loss burst too large", (&Injection{Set: Set{Loss: &Loss{Rate: 0.1, Burst: math.MaxInt}}}).Validate()},
		{"delay too long", (&Injection{Set: Set{Delay: &Delay{Base: 31 * sec}}}).Validate()},
		{"jitter too long", (&Injection{Set: Set{Delay: &Delay{Jitter: 2000000 * 3600 * sec}}}).Validate()},
		{"delay sum too long", (&Injection{Set: Set{Delay: &Delay{Base: 20 * sec, Jitter: 11 * sec}}}).Validate()},
		{"delay sum overflow", (&Injection{Set: Set{Delay: &Delay{Base: math.MaxInt64, Jitter: math.MaxInt64}}}).Validate()},
		{"rtsp status 200", (&Injection{Set: Set{RTSPError: &RTSPError{Method: "SETUP", Status: 200}}}).Validate()},
		{"rtsp status 299", (&Injection{Set: Set{RTSPError: &RTSPError{Status: 299}}}).Validate()},
		{"rtsp status 600", (&Injection{Set: Set{RTSPError: &RTSPError{Status: 600}}}).Validate()},
		{"rtsp method", (&Injection{Set: Set{RTSPError: &RTSPError{Method: "BOGUS", Status: 503}}}).Validate()},
		{"ts_jump too large", (&Injection{Set: Set{TSJump: &TSJump{Offset: math.MaxInt64}}}).Validate()},
		{"clock_skew too small", (&Injection{Set: Set{ClockSkew: &ClockSkew{Offset: math.MinInt64}}}).Validate()},
		{"onvif_delay too long", (&Injection{Set: Set{ONVIFDelay: &ONVIFDelay{Delay: math.MaxInt64}}}).Validate()},
		{"for too long", (&Injection{Set: Set{Freeze: &Freeze{}}, For: math.MaxInt64}).Validate()},
		{"step end overflow", (&Scenario{Steps: []Step{{After: math.MaxInt64, Set: Set{Freeze: &Freeze{}}, For: math.MaxInt64}}}).Validate()},
		{"onvif delay", (&Injection{Set: Set{ONVIFDelay: &ONVIFDelay{Delay: -sec}}}).Validate()},
		{"empty injection", (&Injection{}).Validate()},
		{"negative for", (&Injection{Set: Set{Freeze: &Freeze{}}, For: -sec}).Validate()},
		{"empty step", (&Scenario{Steps: []Step{{After: sec}}}).Validate()},
		{"negative after", (&Scenario{Steps: []Step{{After: -sec, Set: Set{Freeze: &Freeze{}}}}}).Validate()},
		{"loop without for", (&Scenario{Loop: true, Steps: []Step{{Set: Set{Freeze: &Freeze{}}, For: sec}, {After: sec, Set: Set{Freeze: &Freeze{}}}}}).Validate()},
		{"loop zero cycle", (&Scenario{Loop: true, Steps: []Step{{Set: Set{Disconnect: &Disconnect{}}}}}).Validate()},
		{"loop disconnect at end", (&Scenario{Loop: true, Steps: []Step{{Set: Set{Freeze: &Freeze{}}, For: sec}, {After: sec, Set: Set{Disconnect: &Disconnect{}}}}}).Validate()},
	}
	for _, c := range bad {
		if c.err == nil {
			t.Errorf("%s: want error", c.name)
		}
	}
	good := []error{
		(&Injection{Set: fullSet()}).Validate(),
		(&Injection{Set: Set{Delay: &Delay{Base: 15 * sec, Jitter: 15 * sec}}}).Validate(),
		(&Injection{Set: Set{RTSPError: &RTSPError{Method: "describe", Status: 301}}}).Validate(),
		(&Scenario{Steps: []Step{{After: sec, Set: Set{Freeze: &Freeze{}}}}}).Validate(),
		(&Scenario{Loop: true, Steps: []Step{{Set: Set{Freeze: &Freeze{}}, For: 2 * sec}, {After: sec, Set: Set{Disconnect: &Disconnect{}}}}}).Validate(),
	}
	for i, err := range good {
		if err != nil {
			t.Errorf("good[%d]: %v", i, err)
		}
	}
}

func TestParseRTSPError(t *testing.T) {
	e, err := ParseRTSPError("describe=503")
	if err != nil || *e != (RTSPError{Method: "DESCRIBE", Status: 503}) {
		t.Fatalf("got %+v, %v", e, err)
	}
	if !e.Matches("DESCRIBE") || e.Matches("SETUP") {
		t.Fatal("Matches")
	}
	e, err = ParseRTSPError("454")
	if err != nil || e.Method != "" || !e.Matches("PLAY") {
		t.Fatalf("got %+v, %v", e, err)
	}
	for _, s := range []string{"DESCRIBE=", "DESCRIBE=abc", "DESCRIBE=5", "=99999", "SETUP=200", "BOGUS=503"} {
		if _, err := ParseRTSPError(s); err == nil {
			t.Errorf("%q: want error", s)
		}
	}
}

func TestNullFaults(t *testing.T) {
	yamlStrict := func(src string, v any) error { return yaml.UnmarshalWithOptions([]byte(src), v, yaml.Strict()) }
	accepted := []Kind{KindOffline, KindDisconnect, KindFreeze, KindIDROnly, KindAuthFail, KindTSJump}
	rejected := []Kind{KindLoss, KindDelay, KindRTSPError, KindONVIFError, KindONVIFDelay, KindClockSkew}

	type tcase struct{ name, src string }
	// Each step also has another (non-null) fault, so that "no fault
	// specified" cannot be what catches a dropped null.
	companion := func(k Kind) Kind {
		if k == KindAuthFail {
			return KindFreeze
		}
		return KindAuthFail
	}
	srcs := func(k Kind) []tcase {
		o := string(companion(k))
		return []tcase{
			{"yaml-empty", "steps:\n  - after: 1s\n    " + o + ": {}\n    " + string(k) + ":\n    for: 2s\n"},
			{"yaml-null", "steps:\n  - after: 1s\n    " + o + ": {}\n    " + string(k) + ": null\n    for: 2s\n"},
			{"yaml-tilde", "steps:\n  - after: 1s\n    " + o + ": {}\n    " + string(k) + ": ~\n    for: 2s\n"},
			{"json", `{"steps":[{"after":"1s","` + o + `":{},"` + string(k) + `":null,"for":"2s"}]}`},
		}
	}
	dec := func(name, src string, v any) error {
		if name == "json" {
			return json.Unmarshal([]byte(src), v)
		}
		return yamlStrict(src, v)
	}
	for _, k := range accepted {
		for _, c := range srcs(k) {
			var sc Scenario
			if err := dec(c.name, c.src, &sc); err != nil {
				t.Errorf("%s %s: %v", c.name, k, err)
				continue
			}
			st := sc.Steps[0]
			if !st.Has(k) || !st.Has(companion(k)) || st.After != Duration(time.Second) || st.For != Duration(2*time.Second) {
				t.Errorf("%s %s: got %+v", c.name, k, st)
			}
		}
	}
	for _, k := range rejected {
		for _, c := range srcs(k) {
			var sc Scenario
			if err := dec(c.name, c.src, &sc); err == nil || !strings.Contains(err.Error(), "must not be null") {
				t.Errorf("%s %s: want null error, got %v", c.name, k, err)
			}
		}
	}

	// Injection, both codecs.
	var in Injection
	if err := json.Unmarshal([]byte(`{"freeze":null,"for":"3s"}`), &in); err != nil || in.Freeze == nil || in.For != Duration(3*time.Second) {
		t.Fatalf("json injection: %+v, %v", in, err)
	}
	if err := json.Unmarshal([]byte(`{"loss":null}`), &in); err == nil {
		t.Fatal("json injection loss null: want error")
	}
	in = Injection{}
	if err := yamlStrict("offline:\nfor: 3s\n", &in); err != nil || in.Offline == nil || in.For != Duration(3*time.Second) {
		t.Fatalf("yaml injection: %+v, %v", in, err)
	}
	if err := yamlStrict("clock_skew:\n", &in); err == nil {
		t.Fatal("yaml injection clock_skew null: want error")
	}
	// Strict mode still rejects unknown keys through the custom unmarshalers.
	if err := yamlStrict("bogus: {}\nfreeze: {}\n", &in); err == nil {
		t.Fatal("want unknown key error")
	}
}

func TestJSONAlwaysStrict(t *testing.T) {
	// Plain json.Unmarshal (no DisallowUnknownFields) on the outside.
	bad := []struct {
		name string
		src  string
		v    any
	}{
		{"injection top-level", `{"freeze":{},"bogus":1}`, new(Injection)},
		{"injection param", `{"loss":{"rat":0.1}}`, new(Injection)},
		{"step top-level", `{"steps":[{"after":"1s","freeze":{},"bogus":1}]}`, new(Scenario)},
		{"step param", `{"steps":[{"after":"1s","loss":{"rate":0.1,"brust":2}}]}`, new(Scenario)},
	}
	for _, c := range bad {
		if err := json.Unmarshal([]byte(c.src), c.v); err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: want unknown field error, got %v", c.name, err)
		}
	}
	var in Injection
	if err := json.Unmarshal([]byte(`{"loss":{"rate":0.1},"for":"1s"}`), &in); err != nil {
		t.Fatal(err)
	}
}

func TestJSONNullKeysCaseInsensitive(t *testing.T) {
	var in Injection
	if err := json.Unmarshal([]byte(`{"FREEZE":null,"Auth_Fail":null}`), &in); err != nil || in.Freeze == nil || in.AuthFail == nil {
		t.Fatalf("got %+v, %v", in, err)
	}
	if err := json.Unmarshal([]byte(`{"LOSS":null}`), &in); err == nil || !strings.Contains(err.Error(), "must not be null") {
		t.Fatalf("want null error, got %v", err)
	}
	var sc Scenario
	if err := json.Unmarshal([]byte(`{"steps":[{"after":"1s","Freeze":null}]}`), &sc); err != nil || sc.Steps[0].Freeze == nil {
		t.Fatalf("got %+v, %v", sc, err)
	}
	if err := json.Unmarshal([]byte(`{"steps":[{"after":"1s","freeze":{},"Clock_Skew":null}]}`), &sc); err == nil || !strings.Contains(err.Error(), "must not be null") {
		t.Fatalf("want null error, got %v", err)
	}
}

func TestONVIFMatches(t *testing.T) {
	all := &ONVIFError{}
	some := &ONVIFDelay{Actions: []string{"GetProfiles"}}
	if !all.Matches("GetStreamUri") || !some.Matches("getprofiles") || some.Matches("GetStreamUri") {
		t.Fatal("Matches")
	}
}
