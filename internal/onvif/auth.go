package onvif

import (
	"container/heap"
	"crypto/hmac"
	"crypto/md5" // HTTP Digest (RFC 2617) as used by ONVIF clients requires MD5.
	"crypto/rand"
	"crypto/sha1" // WS-Security UsernameToken PasswordDigest is defined with SHA-1.
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
)

// authResult is the outcome of authenticating a request.
type authResult int

const (
	authOK authResult = iota
	// authMissing: no credentials at all. Answered with 401 + Digest challenge.
	authMissing
	// authBadWSSE: a UsernameToken was sent but rejected. Answered with 400.
	authBadWSSE
	// authBadDigest: an HTTP Digest Authorization was sent but rejected.
	// Answered with 401 + a fresh challenge.
	authBadDigest
	// authStaleDigest: the digest was correct but the server nonce expired.
	authStaleDigest
)

// authenticator verifies WS-Security UsernameToken and HTTP Digest
// credentials.
type authenticator struct {
	tolerance time.Duration
	realm     string
	key       []byte // HMAC key for HTTP Digest server nonces
	nonces    *nonceCache
	// now is the real clock used for HTTP Digest server nonce age (not the
	// device clock, which may be skewed by hooks).
	now func() time.Time
}

const digestNonceLifetime = 5 * time.Minute

func newAuthenticator(tolerance time.Duration, realm string) *authenticator {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("onvif: crypto/rand failed: " + err.Error())
	}
	return &authenticator{
		tolerance: tolerance,
		realm:     realm,
		key:       key,
		nonces:    newNonceCache(nonceCacheSize),
		now:       time.Now,
	}
}

// authenticate checks the credentials of r against cred. deviceNow is the
// device clock (including any injected skew) used to validate Created.
// When both a UsernameToken and an HTTP Digest header are present, the
// request is accepted if either one is valid.
func (a *authenticator) authenticate(r *http.Request, tok *usernameToken, cred Credentials, deviceNow time.Time) authResult {
	authz := r.Header.Get("Authorization")
	hasDigest := hasDigestHeader(r)
	if tok == nil && !hasDigest {
		return authMissing
	}
	res := authMissing
	if hasDigest {
		res = a.checkDigest(r, authz[7:], cred)
		if res == authOK {
			return authOK
		}
	}
	if tok != nil {
		if a.checkWSSE(tok, cred, deviceNow) {
			return authOK
		}
		if !hasDigest {
			return authBadWSSE
		}
	}
	return res
}

// forcedFailure returns the failure a request would get with wrong
// credentials, used for injected authentication failures.
func forcedFailure(r *http.Request, tok *usernameToken) authResult {
	switch {
	case hasDigestHeader(r):
		return authBadDigest
	case tok != nil:
		return authBadWSSE
	default:
		return authMissing
	}
}

func hasDigestHeader(r *http.Request) bool {
	authz := r.Header.Get("Authorization")
	return len(authz) > 7 && strings.EqualFold(authz[:7], "Digest ")
}

// checkWSSE validates a UsernameToken (PasswordDigest or PasswordText).
func (a *authenticator) checkWSSE(tok *usernameToken, cred Credentials, deviceNow time.Time) bool {
	if !constEq(strings.TrimSpace(tok.Username), cred.Username) {
		return false
	}
	created := strings.TrimSpace(tok.Created)
	nonce := strings.TrimSpace(tok.Nonce.Value)
	pwType := strings.TrimSpace(tok.Password.Type)
	pw := tok.Password.Value

	// The decoded bytes are both hashed and used as the replay cache key:
	// Base64 has many spellings of the same bytes (line breaks, non-zero
	// padding bits), so keying on the text would let replays through.
	raw, err := base64.StdEncoding.DecodeString(nonce)
	if err != nil {
		// Not Base64 despite the EncodingType: some clients hash the nonce
		// text as is.
		raw = []byte(nonce)
	}

	switch pwType {
	case wssPwDig:
		// ONVIF clients always send Created and Nonce with a digest.
		if created == "" || nonce == "" {
			return false
		}
		h := sha1.New()
		h.Write(raw)
		h.Write([]byte(created))
		h.Write([]byte(cred.Password))
		want := base64.StdEncoding.EncodeToString(h.Sum(nil))
		if !constEq(strings.TrimSpace(pw), want) {
			return false
		}
	case wssPwText, "":
		// An absent Type means PasswordText (WSS UsernameToken Profile 1.0).
		if !constEq(pw, cred.Password) {
			return false
		}
	default:
		return false
	}

	// A replayed token passes the Created check only while
	// deviceNow <= Created+tolerance, so the nonce is remembered until then,
	// measured on the same (possibly skewed) device clock. Without Created
	// there is no such bound and the nonce is remembered for one tolerance.
	expires := deviceNow.Add(a.tolerance)
	if created != "" {
		t, err := parseCreated(created)
		if err != nil {
			return false
		}
		if d := deviceNow.Sub(t); d > a.tolerance || d < -a.tolerance {
			return false
		}
		expires = t.Add(a.tolerance)
	}
	if nonce != "" {
		if !a.nonces.add(cred.Username+"\x00"+string(raw), expires, deviceNow) {
			return false // replayed nonce
		}
	}
	return true
}

// parseCreated parses an xs:dateTime. A missing time zone is taken as UTC.
func parseCreated(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.ParseInLocation("2006-01-02T15:04:05.999999999", s, time.UTC)
	}
	return t, err
}

// challenge returns the WWW-Authenticate header value for HTTP Digest.
func (a *authenticator) challenge(stale bool) string {
	s := `Digest realm=` + quoteParam(a.realm) + `, qop="auth", algorithm=MD5, nonce="` + a.newServerNonce() + `"`
	if stale {
		s += `, stale=true`
	}
	return s
}

// quoteParam returns v as an HTTP quoted-string. Unlike %q it keeps
// non-ASCII characters as they are, so the realm the client hashes is the
// realm we compare against.
func quoteParam(v string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v) + `"`
}

// newServerNonce returns base64(timestamp || HMAC(key, timestamp)) so that
// nonces can be verified without server side state.
func (a *authenticator) newServerNonce() string {
	buf := make([]byte, 8, 8+sha256.Size)
	binary.BigEndian.PutUint64(buf, uint64(a.now().UnixNano()))
	m := hmac.New(sha256.New, a.key)
	m.Write(buf)
	return base64.RawURLEncoding.EncodeToString(m.Sum(buf))
}

// verifyServerNonce reports whether nonce was issued by us and whether it
// is still fresh.
func (a *authenticator) verifyServerNonce(nonce string) (valid, fresh bool) {
	raw, err := base64.RawURLEncoding.DecodeString(nonce)
	if err != nil || len(raw) != 8+sha256.Size {
		return false, false
	}
	m := hmac.New(sha256.New, a.key)
	m.Write(raw[:8])
	if !hmac.Equal(m.Sum(nil), raw[8:]) {
		return false, false
	}
	issued := time.Unix(0, int64(binary.BigEndian.Uint64(raw[:8])))
	return true, a.now().Sub(issued) <= digestNonceLifetime
}

// checkDigest validates an RFC 2617 / 7616 Digest (MD5, qop=auth or none).
// The nonce count is not tracked: some clients resend nc=00000001.
func (a *authenticator) checkDigest(r *http.Request, params string, cred Credentials) authResult {
	p := parseDigestParams(params)
	if alg := p["algorithm"]; alg != "" && !strings.EqualFold(alg, "MD5") {
		return authBadDigest
	}
	if p["realm"] != a.realm || !constEq(p["username"], cred.Username) {
		return authBadDigest
	}
	uri := p["uri"]
	if uri != r.RequestURI && uri != r.URL.Path {
		return authBadDigest
	}
	valid, fresh := a.verifyServerNonce(p["nonce"])
	if !valid {
		return authBadDigest
	}
	ha1 := md5hex(cred.Username + ":" + a.realm + ":" + cred.Password)
	ha2 := md5hex(r.Method + ":" + uri)
	var want string
	switch p["qop"] {
	case "auth":
		// RFC 7616: nc (8 hex digits) and cnonce are mandatory with qop.
		if !isNC(p["nc"]) || p["cnonce"] == "" {
			return authBadDigest
		}
		want = md5hex(strings.Join([]string{ha1, p["nonce"], p["nc"], p["cnonce"], "auth", ha2}, ":"))
	case "":
		want = md5hex(ha1 + ":" + p["nonce"] + ":" + ha2)
	default:
		return authBadDigest
	}
	if !constEq(strings.ToLower(p["response"]), want) {
		return authBadDigest
	}
	if !fresh {
		return authStaleDigest
	}
	return authOK
}

// parseDigestParams parses a comma separated list of key=value or
// key="quoted value" pairs.
func parseDigestParams(s string) map[string]string {
	out := map[string]string{}
	for {
		s = strings.TrimLeft(s, " \t,")
		if s == "" {
			return out
		}
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			return out
		}
		key := strings.ToLower(strings.TrimSpace(s[:eq]))
		s = strings.TrimLeft(s[eq+1:], " \t")
		var val string
		if strings.HasPrefix(s, `"`) {
			var b strings.Builder
			i := 1
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				b.WriteByte(s[i])
			}
			val = b.String()
			if i < len(s) {
				i++
			}
			s = s[i:]
		} else {
			end := strings.IndexByte(s, ',')
			if end < 0 {
				end = len(s)
			}
			val = strings.TrimSpace(s[:end])
			s = s[end:]
		}
		out[key] = val
	}
}

// isNC reports whether s is a nonce count: exactly 8 hex digits.
func isNC(s string) bool {
	if len(s) != 8 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func constEq(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

const nonceCacheSize = 8192

// nonceCache remembers WS-Security nonces to detect replays. Entries are
// pruned in expiry order with a min-heap, since expiries depend on the
// client's Created and are not monotonic.
//
// Limitations: when the cache holds maxEntries live nonces, the one closest
// to expiry is evicted early (bounding memory under floods), so a replay of
// it is no longer detected. A pruned nonce is also forgotten if the device
// clock later moves backwards (e.g. Hooks.ClockOffset decreases).
type nonceCache struct {
	mu   sync.Mutex
	max  int
	seen map[string]time.Time
	heap expiryHeap
}

func newNonceCache(maxEntries int) *nonceCache {
	return &nonceCache{max: maxEntries, seen: make(map[string]time.Time)}
}

// add records key until expires. It returns false if key is already
// recorded and not expired at now. An entry is still live at exactly its
// expiry, matching the inclusive bound of the Created check.
func (c *nonceCache) add(key string, expires, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.heap.Len() > 0 && (now.After(c.heap[0].expires) || c.heap.Len() >= c.max) {
		e := heap.Pop(&c.heap).(nonceEntry)
		delete(c.seen, e.key)
	}
	if _, ok := c.seen[key]; ok {
		return false
	}
	c.seen[key] = expires
	heap.Push(&c.heap, nonceEntry{key: key, expires: expires})
	return true
}

type nonceEntry struct {
	key     string
	expires time.Time
}

// expiryHeap is a container/heap of nonce entries, earliest expiry first.
type expiryHeap []nonceEntry

func (h expiryHeap) Len() int           { return len(h) }
func (h expiryHeap) Less(i, j int) bool { return h[i].expires.Before(h[j].expires) }
func (h expiryHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *expiryHeap) Push(x any)        { *h = append(*h, x.(nonceEntry)) }
func (h *expiryHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	*h = old[:len(old)-1]
	return e
}
