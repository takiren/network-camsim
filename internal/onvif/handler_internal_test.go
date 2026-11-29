package onvif

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestValidHost(t *testing.T) {
	for _, h := range []string{
		"cams", "cams:8080", "cams.example.", "cam_01.local:1", "192.0.2.1", "192.0.2.1:65535",
		"[::1]", "[::1]:8080", "[fd00::5]:80",
	} {
		if !validHost(h) {
			t.Errorf("validHost(%q) = false", h)
		}
	}
	for _, h := range []string{
		"", ":1234", "a:b:c", "::1", "[::1", "[::1]x", "[::1]:", "[192.0.2.1]", "[fe80::1%eth0]",
		"cams:", "cams:0", "cams:65536", "cams:+80", "cams:x", "-cams", "cams-", "a..b", "a b", "a/b",
		strings.Repeat("a", 64), strings.Repeat("a.", 127) + "aa",
	} {
		if validHost(h) {
			t.Errorf("validHost(%q) = true", h)
		}
	}
}

func TestRequestHostFallback(t *testing.T) {
	local := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 8080}
	for host, want := range map[string]string{
		"cams:18080": "cams:18080",
		"":           "192.0.2.7:8080",
		":1234":      "192.0.2.7:8080",
		"a:b:c":      "192.0.2.7:8080",
	} {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Host = host
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(local)))
		if got := requestHost(r); got != want {
			t.Errorf("requestHost(Host %q) = %q, want %q", host, got, want)
		}
	}
}

type staticDevice struct{}

func (staticDevice) Info() DeviceInfo { return DeviceInfo{Name: "x"} }
func (staticDevice) Credentials() (Credentials, bool) {
	return Credentials{Username: "admin", Password: "pw"}, true
}
func (staticDevice) Video() VideoInfo                  { return VideoInfo{} }
func (staticDevice) ServiceURL(string, Service) string { return "" }
func (staticDevice) StreamURI(string) string           { return "" }
func (staticDevice) SnapshotURI(string) string         { return "" }
func (staticDevice) Now() time.Time                    { return time.Now() }

// TestProtectStaleNonce: a correct digest with an expired server nonce gets
// 401 with stale=true, so the client retries without asking for a password.
func TestProtectStaleNonce(t *testing.T) {
	h := NewHandler(staticDevice{}, Options{})
	now := time.Now()
	h.auth.now = func() time.Time { return now }
	p := h.Protect(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	nonce := h.auth.newServerNonce()
	ha1 := md5hex("admin:" + DefaultRealm + ":pw")
	ha2 := md5hex("GET:/snapshot.jpg")
	resp := md5hex(strings.Join([]string{ha1, nonce, "00000001", "c0ffee", "auth", ha2}, ":"))
	authz := `Digest username="admin", realm="` + DefaultRealm + `", nonce="` + nonce +
		`", uri="/snapshot.jpg", qop=auth, nc=00000001, cnonce="c0ffee", response="` + resp + `"`
	serve := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/snapshot.jpg", nil)
		r.Header.Set("Authorization", authz)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w
	}

	if w := serve(); w.Code != http.StatusOK {
		t.Fatalf("fresh nonce: status %d", w.Code)
	}
	now = now.Add(digestNonceLifetime + time.Second)
	w := serve()
	if ch := w.Header().Get("WWW-Authenticate"); w.Code != http.StatusUnauthorized || !strings.Contains(ch, "stale=true") {
		t.Errorf("expired nonce: status %d, WWW-Authenticate %q", w.Code, ch)
	}
}
