package client

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/goccy/go-yaml"
	"go.uber.org/goleak"

	"github.com/takiren/network-camsim/internal/api"
	"github.com/takiren/network-camsim/internal/config"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestResolveAPI(t *testing.T) {
	t.Setenv(EnvAPI, "")
	if got := ResolveAPI(""); got != DefaultAPI {
		t.Errorf("default = %q", got)
	}
	t.Setenv(EnvAPI, "http://env:1")
	if got := ResolveAPI(""); got != "http://env:1" {
		t.Errorf("env = %q", got)
	}
	if got := ResolveAPI("http://flag:2"); got != "http://flag:2" {
		t.Errorf("flag = %q", got)
	}
}

func TestNew(t *testing.T) {
	for _, ok := range []string{"http://127.0.0.1:9000", "127.0.0.1:9000", "https://cams.example/", "http://h:1/prefix"} {
		if _, err := New(ok, nil); err != nil {
			t.Errorf("New(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"ftp://h:1", "http://", "http://h:1\x7f"} {
		if _, err := New(bad, nil); err == nil {
			t.Errorf("New(%q) succeeded", bad)
		}
	}
}

func newClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL+"/", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func TestRequests(t *testing.T) {
	var got []string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.RequestURI())
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/status":
			writeJSON(w, 200, api.Status{Version: "v", Cameras: []api.Camera{{Name: "a"}}})
		case "GET /api/v1/cameras":
			writeJSON(w, 200, api.CameraList{Cameras: []api.Camera{{Name: "a"}, {Name: "b"}}})
		case "GET /api/v1/cameras/a":
			writeJSON(w, 200, api.CameraDetail{Camera: api.Camera{Name: "a"}, IP: "10.0.0.1"})
		case "DELETE /api/v1/cameras/a":
			writeJSON(w, 200, api.Removed{Removed: []string{"a"}})
		case "DELETE /api/v1/cameras":
			writeJSON(w, 200, api.Removed{Removed: []string{"g-1", "g-2"}})
		case "GET /api/v1/config":
			w.Header().Set("Content-Type", "application/yaml")
			_, _ = io.WriteString(w, "version: 1\n")
		default:
			http.NotFound(w, r)
		}
	})
	ctx := t.Context()
	st, err := c.Status(ctx)
	if err != nil || st.Version != "v" || len(st.Cameras) != 1 {
		t.Errorf("Status = %+v, %v", st, err)
	}
	cams, err := c.Cameras(ctx)
	if err != nil || len(cams) != 2 {
		t.Errorf("Cameras = %+v, %v", cams, err)
	}
	d, err := c.Camera(ctx, "a")
	if err != nil || d.Name != "a" || d.IP != "10.0.0.1" {
		t.Errorf("Camera = %+v, %v", d, err)
	}
	if err := c.RemoveCamera(ctx, "a"); err != nil {
		t.Errorf("RemoveCamera: %v", err)
	}
	removed, err := c.RemoveMatching(ctx, "g-*")
	if err != nil || !slices.Equal(removed, []string{"g-1", "g-2"}) {
		t.Errorf("RemoveMatching = %v, %v", removed, err)
	}
	cfg, err := c.Config(ctx)
	if err != nil || string(cfg) != "version: 1\n" {
		t.Errorf("Config = %q, %v", cfg, err)
	}
	want := []string{
		"GET /api/v1/status",
		"GET /api/v1/cameras",
		"GET /api/v1/cameras/a",
		"DELETE /api/v1/cameras/a",
		"DELETE /api/v1/cameras?match=g-%2A",
		"GET /api/v1/config",
	}
	if !slices.Equal(got, want) {
		t.Errorf("requests\n got %q\nwant %q", got, want)
	}
}

func TestAddCamerasBody(t *testing.T) {
	var body []byte
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/cameras" || r.Header.Get("Content-Type") != "application/yaml" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		body, _ = io.ReadAll(r.Body)
		writeJSON(w, http.StatusCreated, api.CameraList{Cameras: []api.Camera{{Name: "gate-01"}}})
	})

	var withFaults config.CameraSpec
	if err := yaml.Unmarshal([]byte("{name: x, faults: {steps: [{after: 1s, offline: {}}]}}"), &withFaults); err != nil {
		t.Fatal(err)
	}
	count, user, model := 3, "u", "M"
	specs := []config.CameraSpec{
		{Name: "gate", Count: &count, CameraSettings: config.CameraSettings{
			Auth:   &config.AuthSpec{User: &user},
			Device: &config.DeviceSpec{Model: &model},
			Faults: withFaults.Faults,
		}},
		{Name: "open", IP: "10.0.0.5", CameraSettings: config.CameraSettings{Auth: &config.AuthSpec{Disabled: true}}},
	}
	added, err := c.AddCameras(t.Context(), specs)
	if err != nil || len(added) != 1 {
		t.Fatalf("AddCameras = %v, %v", added, err)
	}
	// The server decodes the body as the configuration file does.
	var back []config.CameraSpec
	if err := yaml.UnmarshalWithOptions(body, &back, yaml.DisallowUnknownField()); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if len(back) != 2 || back[0].Name != "gate" || back[0].Count == nil || *back[0].Count != 3 ||
		*back[0].Auth.User != "u" || back[0].Auth.Password != nil || *back[0].Device.Model != "M" {
		t.Errorf("decoded %s as %+v", body, back)
	}
	var f struct {
		Steps []map[string]any `yaml:"steps"`
	}
	if err := back[0].Faults.Decode(&f); err != nil || len(f.Steps) != 1 {
		t.Errorf("faults = %+v, %v (body %s)", f, err, body)
	}
	if !back[1].Auth.Disabled || back[1].IP != "10.0.0.5" || back[1].Count != nil {
		t.Errorf("decoded %s as %+v", body, back[1])
	}
}

func TestAddCamerasKeepsStrings(t *testing.T) {
	// Values YAML or JSON could take for numbers, booleans or null must reach
	// the server as the strings they are.
	var body []byte
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		writeJSON(w, http.StatusCreated, api.CameraList{})
	})
	for _, pw := range []string{".inf", "-.Inf", ".NaN", "123", "0x1f", "yes", "null", "~", "", "a: b", "- x", "'q'", `"dq"`, "#c"} {
		p := pw
		if _, err := c.AddCameras(t.Context(), []config.CameraSpec{{Name: "x", CameraSettings: config.CameraSettings{Auth: &config.AuthSpec{Password: &p}}}}); err != nil {
			t.Errorf("password %q: %v", pw, err)
			continue
		}
		var back []config.CameraSpec
		if err := yaml.UnmarshalWithOptions(body, &back, yaml.DisallowUnknownField()); err != nil {
			t.Errorf("password %q: decode %s: %v", pw, body, err)
			continue
		}
		if len(back) != 1 || back[0].Auth == nil || back[0].Auth.Password == nil || *back[0].Auth.Password != pw {
			t.Errorf("password %q: sent %s", pw, body)
		}
	}
}

func TestRemoveMatchingPartialFailure(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusInternalServerError, api.Error{Error: "boom", Removed: []string{"g-1"}})
	})
	removed, err := c.RemoveMatching(t.Context(), "g-*")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Message != "boom" || !slices.Equal(removed, []string{"g-1"}) {
		t.Errorf("RemoveMatching = %v, %v", removed, err)
	}
}

func TestAPIError(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/cameras/plain" {
			http.Error(w, "plain failure", http.StatusBadGateway)
			return
		}
		writeJSON(w, http.StatusNotFound, api.Error{Error: `camera "x": camera not found`})
	})
	_, err := c.Camera(t.Context(), "x")
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusNotFound || ae.Message != `camera "x": camera not found` {
		t.Errorf("err = %v", err)
	}
	if errors.Is(err, ErrUnreachable) {
		t.Error("an API error is reported as unreachable")
	}
	_, err = c.Camera(t.Context(), "plain")
	if !errors.As(err, &ae) || ae.Message != "plain failure" {
		t.Errorf("err = %v", err)
	}
}

func TestUnreachable(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	c, err := New(addr, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Status(t.Context()); !errors.Is(err, ErrUnreachable) {
		t.Errorf("err = %v, want ErrUnreachable", err)
	}
}
