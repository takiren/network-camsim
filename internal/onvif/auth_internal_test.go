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
	if len(c.seen) > 3 || len(c.order) > 3 {
		t.Errorf("cache grew beyond its limit: %d entries", len(c.seen))
	}
	if c.add("d", exp(t1), t1) {
		t.Error("replay of d accepted")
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
