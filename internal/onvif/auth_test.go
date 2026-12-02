package onvif_test

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/takiren/network-camsim/internal/onvif"
)

func authServer(t *testing.T, opts onvif.Options) (dsvc, msvc string) {
	t.Helper()
	srv := newServerOpts(t, &testDevice{cred: onvif.Credentials{Username: "admin", Password: "pw"}}, opts)
	return srv.URL + "/onvif/device_service", srv.URL + "/onvif/media_service"
}

func TestPreAuthActions(t *testing.T) {
	dsvc, msvc := authServer(t, onvif.Options{})
	for _, body := range []string{
		`<tds:GetSystemDateAndTime/>`, `<tds:GetCapabilities/>`, `<tds:GetServices/>`,
		`<tds:GetServiceCapabilities/>`, `<tds:GetHostname/>`,
	} {
		if r := soap12(t, dsvc, "", body); r.status != http.StatusOK {
			t.Errorf("%s without credentials: status %d", body, r.status)
		}
	}
	// Media GetServiceCapabilities is not PRE_AUTH.
	if r := soap12(t, msvc, "", `<trt:GetServiceCapabilities/>`); r.status != http.StatusUnauthorized {
		t.Errorf("trt:GetServiceCapabilities without credentials: status %d, want 401", r.status)
	}
}

func TestMissingCredentials(t *testing.T) {
	dsvc, _ := authServer(t, onvif.Options{})
	r := soap12(t, dsvc, "", `<tds:GetDeviceInformation/>`)
	if r.status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", r.status)
	}
	if ch := r.header.Get("WWW-Authenticate"); !strings.HasPrefix(ch, "Digest ") || !strings.Contains(ch, `realm="camsim"`) || !strings.Contains(ch, `qop="auth"`) {
		t.Errorf("WWW-Authenticate = %q", ch)
	}
	if got := r.faultCodes(t); got != "s:Sender ter:NotAuthorized" {
		t.Errorf("fault = %q", got)
	}
}

func TestWSSecurity(t *testing.T) {
	dsvc, _ := authServer(t, onvif.Options{})
	req := `<tds:GetDeviceInformation/>`
	now := time.Now()

	tests := []struct {
		name   string
		header string
		status int
	}{
		{"DigestOK", wsse("admin", "pw", true, now, nil), 200},
		{"TextOK", wsse("admin", "pw", false, now, nil), 200},
		{"DigestWithinTolerance", wsse("admin", "pw", true, now.Add(-4*time.Minute), nil), 200},
		{"DigestFutureWithinTolerance", wsse("admin", "pw", true, now.Add(4*time.Minute), nil), 200},
		{"DigestWrongPassword", wsse("admin", "nope", true, now, nil), 400},
		{"TextWrongPassword", wsse("admin", "nope", false, now, nil), 400},
		{"WrongUser", wsse("root", "pw", true, now, nil), 400},
		{"CreatedTooOld", wsse("admin", "pw", true, now.Add(-6*time.Minute), nil), 400},
		{"CreatedTooNew", wsse("admin", "pw", true, now.Add(6*time.Minute), nil), 400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := soap12(t, dsvc, tt.header, req)
			if r.status != tt.status {
				t.Fatalf("status = %d, want %d\n%s", r.status, tt.status, r.raw)
			}
			if tt.status != 200 {
				if got := r.faultCodes(t); got != "s:Sender ter:NotAuthorized" {
					t.Errorf("fault = %q", got)
				}
				if r.header.Get("WWW-Authenticate") != "" {
					t.Errorf("unexpected Digest challenge for a rejected UsernameToken")
				}
			}
		})
	}

	t.Run("NonceReplay", func(t *testing.T) {
		h := wsse("admin", "pw", true, now, []byte("fixed-nonce-0001"))
		if r := soap12(t, dsvc, h, req); r.status != 200 {
			t.Fatalf("first use: status %d", r.status)
		}
		if r := soap12(t, dsvc, h, req); r.status != 400 {
			t.Errorf("replay: status %d, want 400", r.status)
		}
		// A fresh nonce still works.
		if r := soap12(t, dsvc, wsse("admin", "pw", true, now, nil), req); r.status != 200 {
			t.Errorf("fresh nonce: status %d", r.status)
		}
	})

	t.Run("NonceReplayWithOtherBase64Spelling", func(t *testing.T) {
		// "ff" is "ZmY=" in canonical Base64; "ZmZ=" sets padding bits
		// that StdEncoding ignores.
		nonce := []byte("replay-nonceff")
		text := base64.StdEncoding.EncodeToString(nonce)
		if r := soap12(t, dsvc, wsseNonceText("admin", "pw", true, now, nonce, text), req); r.status != 200 {
			t.Fatalf("first use: status %d", r.status)
		}
		if !strings.HasSuffix(text, "ZmY=") {
			t.Fatalf("test nonce encodes to %q, want suffix ZmY=", text)
		}
		for name, spelling := range map[string]string{
			"LineBreak":   text[:8] + "\n" + text[8:],
			"CREntity":    text[:8] + "&#13;" + text[8:],
			"PaddingBits": strings.TrimSuffix(text, "ZmY=") + "ZmZ=",
		} {
			if r := soap12(t, dsvc, wsseNonceText("admin", "pw", true, now, nonce, spelling), req); r.status != 400 {
				t.Errorf("%s replay: status %d, want 400", name, r.status)
			}
		}
	})

	t.Run("FailedAttemptDoesNotBurnNonce", func(t *testing.T) {
		nonce := []byte("fixed-nonce-0002")
		if r := soap12(t, dsvc, wsse("admin", "bad", true, now, nonce), req); r.status != 400 {
			t.Fatalf("bad password: status %d", r.status)
		}
		if r := soap12(t, dsvc, wsse("admin", "pw", true, now, nonce), req); r.status != 200 {
			t.Errorf("good password with same nonce: status %d", r.status)
		}
	})

	t.Run("CustomTolerance", func(t *testing.T) {
		dsvc, _ := authServer(t, onvif.Options{TimeTolerance: time.Minute})
		if r := soap12(t, dsvc, wsse("admin", "pw", true, now.Add(-2*time.Minute), nil), req); r.status != 400 {
			t.Errorf("status = %d, want 400", r.status)
		}
		if r := soap12(t, dsvc, wsse("admin", "pw", true, now.Add(-30*time.Second), nil), req); r.status != 200 {
			t.Errorf("status = %d, want 200", r.status)
		}
	})
}

func TestHTTPDigest(t *testing.T) {
	dsvc, msvc := authServer(t, onvif.Options{})
	body := envelope12("", `<trt:GetProfiles/>`)
	const ct = "application/soap+xml; charset=utf-8"

	first := post(t, msvc, ct, body, nil)
	if first.status != http.StatusUnauthorized {
		t.Fatalf("challenge status = %d", first.status)
	}
	challenge := first.header.Get("WWW-Authenticate")

	authz := digestAuthorization(challenge, "pw", "/onvif/media_service")
	if r := post(t, msvc, ct, body, http.Header{"Authorization": {authz}}); r.status != http.StatusOK {
		t.Fatalf("digest status = %d\n%s", r.status, r.raw)
	}
	// The same server nonce may be reused (nc is not tracked).
	if r := post(t, msvc, ct, body, http.Header{"Authorization": {authz}}); r.status != http.StatusOK {
		t.Errorf("reused nonce status = %d", r.status)
	}

	bad := digestAuthorization(challenge, "wrong", "/onvif/media_service")
	r := post(t, msvc, ct, body, http.Header{"Authorization": {bad}})
	if r.status != http.StatusUnauthorized || r.header.Get("WWW-Authenticate") == "" {
		t.Errorf("wrong password: status %d", r.status)
	}
	if got := r.faultCodes(t); got != "s:Sender ter:NotAuthorized" {
		t.Errorf("fault = %q", got)
	}

	for _, omit := range [][]string{{"nc"}, {"cnonce"}, {"nc", "cnonce"}} {
		h := digestAuthorizationOpts(challenge, "camsim", "pw", "/onvif/media_service", omit...)
		if r := post(t, msvc, ct, body, http.Header{"Authorization": {h}}); r.status != http.StatusUnauthorized {
			t.Errorf("qop=auth without %v: status %d, want 401", omit, r.status)
		}
	}

	forged := digestAuthorization(`Digest nonce="Zm9yZ2Vk"`, "pw", "/onvif/media_service")
	if r := post(t, msvc, ct, body, http.Header{"Authorization": {forged}}); r.status != http.StatusUnauthorized {
		t.Errorf("forged nonce: status %d", r.status)
	}

	wrongURI := digestAuthorization(challenge, "pw", "/onvif/device_service")
	if r := post(t, msvc, ct, body, http.Header{"Authorization": {wrongURI}}); r.status != http.StatusUnauthorized {
		t.Errorf("digest for another URI: status %d", r.status)
	}

	// A valid digest is enough even if a bad UsernameToken is also present.
	authz = digestAuthorization(challenge, "pw", "/onvif/device_service")
	both := envelope12(wsse("admin", "bad", true, time.Now(), nil), `<tds:GetScopes/>`)
	if r := post(t, dsvc, ct, both, http.Header{"Authorization": {authz}}); r.status != http.StatusOK {
		t.Errorf("valid digest + bad token: status %d", r.status)
	}
}

// TestHTTPDigestEmptyProbe: curl --digest first POSTs an empty body and
// expects a challenge before sending the request with credentials.
func TestHTTPDigestEmptyProbe(t *testing.T) {
	const ct = "application/soap+xml; charset=utf-8"
	_, msvc := authServer(t, onvif.Options{})
	r := post(t, msvc, ct, "", nil)
	if r.status != http.StatusUnauthorized || !strings.HasPrefix(r.header.Get("WWW-Authenticate"), "Digest ") {
		t.Errorf("empty body: status %d, WWW-Authenticate %q", r.status, r.header.Get("WWW-Authenticate"))
	}
	// With credentials (or without authentication) an empty body is still
	// malformed.
	authz := digestAuthorization(r.header.Get("WWW-Authenticate"), "pw", "/onvif/media_service")
	if r := post(t, msvc, ct, "", http.Header{"Authorization": {authz}}); r.status != http.StatusBadRequest {
		t.Errorf("empty body with digest: status %d, want 400", r.status)
	}
	_, open := noAuthServer(t)
	if r := post(t, open, ct, "", nil); r.status != http.StatusBadRequest {
		t.Errorf("empty body without auth: status %d, want 400", r.status)
	}
}

func TestHTTPDigestNonASCIIRealm(t *testing.T) {
	const realm = `カメラ "東" \ 1`
	_, msvc := authServer(t, onvif.Options{Realm: realm})
	body := envelope12("", `<trt:GetProfiles/>`)
	const ct = "application/soap+xml; charset=utf-8"
	first := post(t, msvc, ct, body, nil)
	challenge := first.header.Get("WWW-Authenticate")
	if !strings.Contains(challenge, `realm="カメラ \"東\" \\ 1"`) {
		t.Errorf("WWW-Authenticate = %q", challenge)
	}
	authz := digestAuthorizationOpts(challenge, realm, "pw", "/onvif/media_service")
	if r := post(t, msvc, ct, body, http.Header{"Authorization": {authz}}); r.status != http.StatusOK {
		t.Errorf("status = %d\n%s", r.status, r.raw)
	}
}

func TestAuthDisabled(t *testing.T) {
	dsvc, msvc := noAuthServer(t)
	if r := soap12(t, dsvc, "", `<tds:GetDeviceInformation/>`); r.status != 200 {
		t.Errorf("GetDeviceInformation: status %d", r.status)
	}
	// Credentials, even wrong ones, are ignored.
	if r := soap12(t, msvc, wsse("x", "y", true, time.Now(), nil), `<trt:GetProfiles/>`); r.status != 200 {
		t.Errorf("GetProfiles with bogus token: status %d", r.status)
	}
}

func TestProtect(t *testing.T) {
	type result struct {
		StatusCode int
		Header     http.Header
	}
	get := func(t *testing.T, url, authz string) result {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return result{resp.StatusCode, resp.Header}
	}
	newProtected := func(t *testing.T, dev *testDevice, hooks ...onvif.Hooks) string {
		t.Helper()
		var o onvif.Options
		if len(hooks) > 0 {
			o.Hooks = hooks[0]
		}
		h := onvif.NewHandler(dev, o)
		srv := httptest.NewServer(h.Protect(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		})))
		t.Cleanup(srv.Close)
		return srv.URL + "/snapshot.jpg"
	}

	t.Run("Enabled", func(t *testing.T) {
		url := newProtected(t, &testDevice{cred: onvif.Credentials{Username: "admin", Password: "pw"}})
		first := get(t, url, "")
		challenge := first.Header.Get("WWW-Authenticate")
		if first.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(challenge, "Digest ") {
			t.Fatalf("no credentials: status %d, WWW-Authenticate %q", first.StatusCode, challenge)
		}
		ok := digestAuthorizationMethod(http.MethodGet, challenge, "camsim", "pw", "/snapshot.jpg")
		if r := get(t, url, ok); r.StatusCode != http.StatusOK {
			t.Errorf("valid digest: status %d", r.StatusCode)
		}
		// A digest computed for POST does not authorize a GET.
		forPost := digestAuthorization(challenge, "pw", "/snapshot.jpg")
		if r := get(t, url, forPost); r.StatusCode != http.StatusUnauthorized {
			t.Errorf("digest for POST: status %d", r.StatusCode)
		}
		bad := digestAuthorizationMethod(http.MethodGet, challenge, "camsim", "wrong", "/snapshot.jpg")
		if r := get(t, url, bad); r.StatusCode != http.StatusUnauthorized || r.Header.Get("WWW-Authenticate") == "" {
			t.Errorf("wrong password: status %d", r.StatusCode)
		}
		basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:pw"))
		if r := get(t, url, basic); r.StatusCode != http.StatusUnauthorized {
			t.Errorf("Basic: status %d, want 401", r.StatusCode)
		}
	})

	t.Run("Disabled", func(t *testing.T) {
		url := newProtected(t, &testDevice{noAuth: true})
		if r := get(t, url, ""); r.StatusCode != http.StatusOK {
			t.Errorf("status %d", r.StatusCode)
		}
	})

	t.Run("ProtectFailAuth", func(t *testing.T) {
		var fail atomic.Bool
		fail.Store(true)
		hooks := onvif.Hooks{ProtectFailAuth: fail.Load}
		url := newProtected(t, &testDevice{cred: onvif.Credentials{Username: "admin", Password: "pw"}}, hooks)
		first := get(t, url, "")
		challenge := first.Header.Get("WWW-Authenticate")
		if first.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(challenge, "Digest ") {
			t.Fatalf("no credentials: status %d, WWW-Authenticate %q", first.StatusCode, challenge)
		}
		ok := digestAuthorizationMethod(http.MethodGet, challenge, "camsim", "pw", "/snapshot.jpg")
		if r := get(t, url, ok); r.StatusCode != http.StatusUnauthorized || r.Header.Get("WWW-Authenticate") == "" {
			t.Errorf("valid digest under auth_fail: status %d", r.StatusCode)
		}
		fail.Store(false)
		if r := get(t, url, ok); r.StatusCode != http.StatusOK {
			t.Errorf("valid digest after auth_fail: status %d", r.StatusCode)
		}

		// Authentication disabled: rejected all the same.
		fail.Store(true)
		open := newProtected(t, &testDevice{noAuth: true}, hooks)
		if r := get(t, open, ""); r.StatusCode != http.StatusUnauthorized {
			t.Errorf("auth none under auth_fail: status %d", r.StatusCode)
		}
	})
}
