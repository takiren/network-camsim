package onvif

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	pathpkg "path"
	"strconv"
	"strings"
	"time"
)

// DefaultTimeTolerance is the default allowed difference between the
// UsernameToken Created time and the device clock.
const DefaultTimeTolerance = 5 * time.Minute

// DefaultRealm is the default HTTP Digest realm.
const DefaultRealm = "camsim"

const maxRequestBody = 1 << 20

// Action identifies a SOAP action.
type Action struct {
	// Service is ServiceDevice or ServiceMedia, or "" when the action is in
	// a namespace this package does not serve.
	Service Service
	// Name is the local name of the first element of the SOAP Body, e.g.
	// "GetStreamUri".
	Name string
}

// Injection tells the handler how to alter one request. The zero value means
// "handle normally".
type Injection struct {
	// Delay is waited before the request is processed (and before the fault
	// below is returned). The wait ends early if the client goes away.
	Delay time.Duration
	// Fault, if non-nil, is returned instead of processing the action.
	// It takes precedence over authentication.
	Fault *Fault
	// FailAuth rejects the request as if the credentials were wrong, even when
	// they are correct or authentication is disabled. PRE_AUTH actions are
	// not affected, since they are never authenticated.
	FailAuth bool
}

// Hooks are the fault injection points (see docs/design.md 8.1). All fields
// are optional and are called for every request, so their result may change
// at runtime.
type Hooks struct {
	// Intercept is called once the action of a well-formed request is known,
	// before authentication.
	Intercept func(ctx context.Context, a Action) Injection
	// ClockOffset is added to Device.Now(). It shifts the time reported by
	// GetSystemDateAndTime and, consistently, the clock used to validate
	// UsernameToken Created, like a camera whose clock is wrong.
	ClockOffset func() time.Duration
	// ProtectFailAuth, if it returns true, makes the handlers returned by
	// Protect reject every request as if the credentials were wrong, even
	// when they are correct or authentication is disabled. SOAP actions use
	// Injection.FailAuth instead.
	ProtectFailAuth func() bool
}

// Options configures a Handler.
type Options struct {
	// TimeTolerance is the allowed skew of UsernameToken Created.
	// Zero means DefaultTimeTolerance.
	TimeTolerance time.Duration
	// Realm is the HTTP Digest realm. Empty means DefaultRealm.
	Realm string
	// Hooks are the fault injection points.
	Hooks Hooks
}

// Handler serves the ONVIF Device and Media (ver10) services of one camera.
// Both services may be mounted on any path (or the same path): requests are
// dispatched on the namespace and local name of the first element of the
// SOAP Body.
type Handler struct {
	dev   Device
	hooks Hooks
	auth  *authenticator
}

// NewHandler returns a handler serving dev.
func NewHandler(dev Device, opts Options) *Handler {
	if opts.TimeTolerance <= 0 {
		opts.TimeTolerance = DefaultTimeTolerance
	}
	if opts.Realm == "" {
		opts.Realm = DefaultRealm
	}
	return &Handler{
		dev:   dev,
		hooks: opts.Hooks,
		auth:  newAuthenticator(opts.TimeTolerance, opts.Realm),
	}
}

// actionFunc handles one action and returns the data for its template.
type actionFunc func(h *Handler, c *call) (*view, error)

type actionDef struct {
	fn actionFunc
	// preAuth actions are answered without authentication (ONVIF access
	// class PRE_AUTH).
	preAuth bool
}

// call is the per-request state passed to action handlers.
type call struct {
	r    *http.Request
	req  *request
	host string
	now  time.Time // device clock including the hook offset
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "ONVIF services accept only POST", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			h.writeFault(w, soap12, errWellFormed("request too large"))
		}
		return
	}
	req, fault := parseRequest(bytes.NewReader(raw))
	if fault != nil {
		// HTTP Digest clients such as curl --digest probe with an empty body
		// first and expect a challenge. An empty body cannot be a PRE_AUTH
		// action, so ask for credentials instead of reporting bad XML.
		if _, enabled := h.dev.Credentials(); enabled && len(bytes.TrimSpace(raw)) == 0 && !hasDigestHeader(r) {
			h.writeAuthFailure(w, req.version, authMissing)
			return
		}
		h.writeFault(w, req.version, fault)
		return
	}

	svc, def := lookupAction(req.action.Space, req.action.Local, r.URL.Path)
	act := Action{Service: svc, Name: req.action.Local}

	var inj Injection
	if h.hooks.Intercept != nil {
		inj = h.hooks.Intercept(r.Context(), act)
	}
	if inj.Delay > 0 {
		t := time.NewTimer(inj.Delay)
		select {
		case <-t.C:
		case <-r.Context().Done():
			t.Stop()
			return
		}
	}
	if inj.Fault != nil {
		h.writeFault(w, req.version, inj.Fault)
		return
	}
	if def == nil {
		h.writeFault(w, req.version, ErrActionNotSupported())
		return
	}

	c := &call{r: r, req: req, host: requestHost(r), now: h.now()}

	if !def.preAuth {
		res := authOK
		cred, enabled := h.dev.Credentials()
		switch {
		case inj.FailAuth:
			res = forcedFailure(r, req.token)
		case enabled:
			res = h.auth.authenticate(r, req.token, cred, c.now)
		}
		if res != authOK {
			h.writeAuthFailure(w, req.version, res)
			return
		}
	}

	v, err := def.fn(h, c)
	if err != nil {
		var f *Fault
		if !errors.As(err, &f) {
			f = errInternal(err.Error())
		}
		h.writeFault(w, req.version, f)
		return
	}
	body, err := render(templateName(svc, req.action.Local), v)
	if err == nil {
		body, err = renderEnvelope(req.version, body)
	}
	if err != nil {
		h.writeFault(w, req.version, errInternal("template: "+err.Error()))
		return
	}
	w.Header().Set("Content-Type", req.version.contentType())
	_, _ = w.Write(body)
}

// templateName returns the template name of an action.
func templateName(svc Service, local string) string {
	if svc == ServiceMedia {
		return "trt:" + local
	}
	return "tds:" + local
}

func (h *Handler) now() time.Time {
	t := h.dev.Now()
	if h.hooks.ClockOffset != nil {
		t = t.Add(h.hooks.ClockOffset())
	}
	return t
}

func (h *Handler) writeFault(w http.ResponseWriter, v soapVersion, f *Fault) {
	if f.Code == "" {
		f = &Fault{Code: CodeReceiver, Subcodes: f.Subcodes, Reason: f.Reason}
	}
	status := f.HTTPStatus()
	if v == soap11 {
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", v.contentType())
	w.WriteHeader(status)
	_, _ = w.Write(renderFault(v, f))
}

// writeAuthFailure answers a failed authentication with ter:NotAuthorized.
//
//   - No credentials, or bad/stale HTTP Digest: HTTP 401 with a Digest
//     challenge, so that HTTP Digest clients can (re)authenticate.
//   - Rejected UsernameToken: HTTP 400 (env:Sender), as the ONVIF Core
//     Specification prescribes for SOAP faults of the sender class
//     (500 for SOAP 1.1, like every SOAP 1.1 fault).
func (h *Handler) writeAuthFailure(w http.ResponseWriter, v soapVersion, res authResult) {
	f := ErrNotAuthorized()
	status := http.StatusUnauthorized
	switch res {
	case authBadWSSE:
		status = f.HTTPStatus()
		if v == soap11 {
			status = http.StatusInternalServerError
		}
	case authStaleDigest:
		w.Header().Set("WWW-Authenticate", h.auth.challenge(true))
	default:
		w.Header().Set("WWW-Authenticate", h.auth.challenge(false))
	}
	w.Header().Set("Content-Type", v.contentType())
	w.WriteHeader(status)
	_, _ = w.Write(renderFault(v, f))
}

// requestHost returns the Host the client used, falling back to the local
// address of the connection when the request has no Host or an unusable one
// (see validHost), so that advertised URLs are always well formed.
func requestHost(r *http.Request) string {
	if validHost(r.Host) {
		return r.Host
	}
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		return a.String()
	}
	return ""
}

// validHost reports whether h is "host", "host:port", "[v6]" or "[v6]:port"
// with a non-empty host that is a DNS name or an IP address (IPv6 only in
// brackets, without zone) and, if present, a port between 1 and 65535.
func validHost(h string) bool {
	host, port := h, ""
	hasPort := false
	if strings.HasPrefix(h, "[") {
		end := strings.IndexByte(h, ']')
		if end < 0 {
			return false
		}
		host = h[1:end]
		switch rest := h[end+1:]; {
		case rest == "":
		case rest[0] == ':':
			port, hasPort = rest[1:], true
		default:
			return false
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return false
		}
	} else {
		if i := strings.LastIndexByte(h, ':'); i >= 0 {
			host, port, hasPort = h[:i], h[i+1:], true
		}
		if !validHostname(host) {
			return false
		}
	}
	if hasPort {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strings.TrimLeft(port, "0123456789") != "" {
			return false
		}
	}
	return true
}

// validHostname reports whether s is a DNS name (letters, digits, '-' and
// '_' in labels of 1 to 63 characters, optionally ending with a dot) or an
// IPv4 address.
func validHostname(s string) bool {
	s = strings.TrimSuffix(s, ".")
	if s == "" || len(s) > 253 {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range []byte(label) {
			ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
			if !ok {
				return false
			}
		}
	}
	return true
}

// localIPv4 returns the local IPv4 address of the connection, or "".
func localIPv4(r *http.Request) string {
	a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return ""
	}
	host, _, err := net.SplitHostPort(a.String())
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		return ip.To4().String()
	}
	return ""
}

// lookupAction finds the handler of an action. Requests whose action element
// has no namespace are resolved by the last element of the URL path
// ("media_service" means Media, anything else Device) to tolerate sloppy
// clients.
func lookupAction(ns, local, path string) (Service, *actionDef) {
	switch ns {
	case nsDevice:
		return ServiceDevice, deviceActions[local]
	case nsMedia:
		return ServiceMedia, mediaActions[local]
	case "":
		if pathpkg.Base(path) == "media_service" {
			return ServiceMedia, mediaActions[local]
		}
		return ServiceDevice, deviceActions[local]
	}
	return "", nil
}

// Protect returns a handler that serves next only to clients authenticated
// with HTTP Digest against the device credentials, using the same realm and
// server nonces as the SOAP services. It is meant for the non-SOAP resources
// of the camera, such as the JPEG snapshot. When authentication is disabled
// (Device.Credentials reports enabled false) every request is served.
//
// Failures get HTTP 401 with a WWW-Authenticate Digest challenge
// (stale=true when only the server nonce expired). Basic is not offered,
// like RTSP (docs/design.md 9.2). Of the hooks, only ProtectFailAuth is
// applied.
func (h *Handler) Protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res := authOK
		cred, enabled := h.dev.Credentials()
		switch {
		case h.hooks.ProtectFailAuth != nil && h.hooks.ProtectFailAuth():
			res = forcedFailure(r, nil)
		case enabled:
			res = h.auth.authenticate(r, nil, cred, h.now())
		}
		switch res {
		case authOK:
			next.ServeHTTP(w, r)
			return
		case authStaleDigest:
			w.Header().Set("WWW-Authenticate", h.auth.challenge(true))
		default:
			w.Header().Set("WWW-Authenticate", h.auth.challenge(false))
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}
