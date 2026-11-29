package onvif

import (
	"reflect"
	"testing"
	"time"
)

func TestNonceCache(t *testing.T) {
	c := newNonceCache(3)
	t0 := time.Unix(1000, 0)
	exp := func(t time.Time) time.Time { return t.Add(10 * time.Second) }

	if !c.add("a", exp(t0), t0) {
		t.Fatal("first add of a failed")
	}
	if c.add("a", exp(t0), t0.Add(time.Second)) {
		t.Fatal("replay of a accepted")
	}
	// After expiry the nonce is forgotten.
	if !c.add("a", exp(t0.Add(11*time.Second)), t0.Add(11*time.Second)) {
		t.Fatal("a not accepted after expiry")
	}
	// The cache is bounded: the oldest entry is evicted.
	t1 := t0.Add(12 * time.Second)
	for _, k := range []string{"b", "c", "d"} {
		if !c.add(k, exp(t1), t1) {
			t.Fatalf("add %s failed", k)
		}
	}
	if len(c.seen) > 3 || c.heap.Len() > 3 {
		t.Errorf("cache grew beyond its limit: %d entries", len(c.seen))
	}
	if c.add("d", exp(t1), t1) {
		t.Error("replay of d accepted")
	}
}

func TestNonceCacheExpiryOrder(t *testing.T) {
	c := newNonceCache(10)
	t0 := time.Unix(1000, 0)
	// Expiries are not in insertion order.
	c.add("late", t0.Add(time.Hour), t0)
	c.add("early", t0.Add(time.Minute), t0)
	now := t0.Add(2 * time.Minute)
	if !c.add("early", now.Add(time.Minute), now) {
		t.Error("expired nonce not forgotten")
	}
	if c.add("late", now.Add(time.Minute), now) {
		t.Error("live nonce forgotten")
	}
}

// TestReplayAfterClockOffsetChange: the replay cache follows the device
// clock, so a token stays rejected as long as it passes the Created check,
// however far the real clock has moved.
func TestReplayAfterClockOffsetChange(t *testing.T) {
	a := newAuthenticator(5*time.Minute, "r")
	realNow := time.Unix(1_000_000, 0)
	a.now = func() time.Time { return realNow }
	cred := Credentials{Username: "u", Password: "p"}
	created := time.Unix(2_000_000, 0) // device clock far ahead (offset)
	tok := &usernameToken{Username: "u", Created: created.UTC().Format(time.RFC3339)}
	tok.Password.Type = wssPwText
	tok.Password.Value = "p"
	tok.Nonce.Value = "bm9uY2U="

	if !a.checkWSSE(tok, cred, created) {
		t.Fatal("first use rejected")
	}
	realNow = realNow.Add(time.Hour)
	if a.checkWSSE(tok, cred, created.Add(4*time.Minute)) {
		t.Error("replay accepted after the real clock moved on")
	}
}

func TestIsNC(t *testing.T) {
	for s, want := range map[string]bool{"00000001": true, "0000000a": true, "1": false, "0000000g": false, "": false} {
		if got := isNC(s); got != want {
			t.Errorf("isNC(%q) = %v, want %v", s, got, want)
		}
	}
}

// TestReplayAtToleranceBoundary: with a frozen clock at exactly
// Created+tolerance the token still passes the Created check, so its nonce
// must still be remembered.
func TestReplayAtToleranceBoundary(t *testing.T) {
	const tol = 5 * time.Minute
	a := newAuthenticator(tol, "r")
	cred := Credentials{Username: "u", Password: "p"}
	created := time.Unix(2_000_000, 0)
	tok := &usernameToken{Username: "u", Created: created.UTC().Format(time.RFC3339)}
	tok.Password.Type = wssPwText
	tok.Password.Value = "p"
	tok.Nonce.Value = "Ym91bmRhcnk="

	boundary := created.Add(tol)
	if !a.checkWSSE(tok, cred, boundary) {
		t.Fatal("first use at the boundary rejected")
	}
	if a.checkWSSE(tok, cred, boundary) {
		t.Error("replay at the boundary accepted")
	}
}

func TestParseDigestParams(t *testing.T) {
	got := parseDigestParams(`username="ad\"min", realm="camsim", nc=00000001, qop=auth, uri="/a,b"`)
	want := map[string]string{"username": `ad"min`, "realm": "camsim", "nc": "00000001", "qop": "auth", "uri": "/a,b"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestServerNonce(t *testing.T) {
	a := newAuthenticator(time.Minute, "r")
	base := time.Now()
	a.now = func() time.Time { return base }
	n := a.newServerNonce()
	if valid, fresh := a.verifyServerNonce(n); !valid || !fresh {
		t.Errorf("new nonce: valid=%v fresh=%v", valid, fresh)
	}
	a.now = func() time.Time { return base.Add(digestNonceLifetime + time.Second) }
	if valid, fresh := a.verifyServerNonce(n); !valid || fresh {
		t.Errorf("old nonce: valid=%v fresh=%v", valid, fresh)
	}
	other := newAuthenticator(time.Minute, "r")
	if valid, _ := other.verifyServerNonce(n); valid {
		t.Error("nonce of another handler accepted")
	}
}
