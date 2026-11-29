package netif

import (
	"errors"
	"net/netip"
	"sync"
	"testing"
)

func mustPool(t *testing.T, cidr string) *Pool {
	t.Helper()
	p, err := NewPool(netip.MustParsePrefix(cidr))
	if err != nil {
		t.Fatalf("NewPool(%s): %v", cidr, err)
	}
	return p
}

func TestNewPoolInvalid(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix netip.Prefix
	}{
		{"zero", netip.Prefix{}},
		{"ipv6", netip.MustParsePrefix("fd00::/64")},
		{"host bits set", netip.MustParsePrefix("172.30.1.5/24")},
		{"4in6", netip.MustParsePrefix("::ffff:172.30.1.0/120")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewPool(tc.prefix); !errors.Is(err, ErrInvalidPool) {
				t.Fatalf("NewPool(%v) error = %v, want ErrInvalidPool", tc.prefix, err)
			}
		})
	}
}

func TestPoolUsableRange(t *testing.T) {
	for _, tc := range []struct {
		cidr        string
		first, last string
	}{
		{"172.30.1.0/24", "172.30.1.1", "172.30.1.254"},
		{"10.0.0.0/16", "10.0.0.1", "10.0.255.254"},
		{"10.0.0.0/30", "10.0.0.1", "10.0.0.2"},
		{"10.0.0.0/31", "10.0.0.0", "10.0.0.1"},
		{"10.0.0.7/32", "10.0.0.7", "10.0.0.7"},
		{"10.0.0.16/28", "10.0.0.17", "10.0.0.30"},
	} {
		t.Run(tc.cidr, func(t *testing.T) {
			p := mustPool(t, tc.cidr)
			first, last := netip.MustParseAddr(tc.first), netip.MustParseAddr(tc.last)
			if p.first != first || p.last != last {
				t.Fatalf("range = %v-%v, want %v-%v", p.first, p.last, first, last)
			}
			if !p.Contains(first) || !p.Contains(last) {
				t.Errorf("Contains(first/last) = false")
			}
			if p.Contains(first.Prev()) || p.Contains(last.Next()) {
				t.Errorf("Contains(outside) = true")
			}
		})
	}
}

func TestPoolContains(t *testing.T) {
	p := mustPool(t, "172.30.1.0/24")
	for addr, want := range map[string]bool{
		"172.30.1.0":         false, // network
		"172.30.1.1":         true,
		"172.30.1.254":       true,
		"172.30.1.255":       false, // broadcast
		"172.30.0.10":        false,
		"172.30.2.1":         false,
		"::ffff:172.30.1.10": true, // IPv4-mapped is unmapped
		"fd00::1":            false,
	} {
		if got := p.Contains(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Contains(%s) = %v, want %v", addr, got, want)
		}
	}
	if p.Contains(netip.Addr{}) {
		t.Errorf("Contains(zero) = true")
	}
}

func TestPoolAllocateLowestFree(t *testing.T) {
	p := mustPool(t, "172.30.1.0/24")
	want := []string{"172.30.1.1", "172.30.1.2", "172.30.1.3"}
	for _, w := range want {
		got, err := p.Allocate()
		if err != nil {
			t.Fatal(err)
		}
		if got.String() != w {
			t.Fatalf("Allocate() = %v, want %s", got, w)
		}
	}

	// Releasing a lower address makes it the next one handed out.
	if err := p.Release(netip.MustParseAddr("172.30.1.2")); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Allocate(); got.String() != "172.30.1.2" {
		t.Fatalf("Allocate() after release = %v, want 172.30.1.2", got)
	}

	// Reserved addresses are skipped.
	if err := p.Reserve(netip.MustParseAddr("172.30.1.4")); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Allocate(); got.String() != "172.30.1.5" {
		t.Fatalf("Allocate() after reserve = %v, want 172.30.1.5", got)
	}
}

func TestPoolExhausted(t *testing.T) {
	p := mustPool(t, "10.0.0.0/30")
	for range 2 {
		if _, err := p.Allocate(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.Allocate(); !errors.Is(err, ErrExhausted) {
		t.Fatalf("Allocate() error = %v, want ErrExhausted", err)
	}

	// /32 at the very top of the address space must terminate too.
	p = mustPool(t, "255.255.255.255/32")
	if got, err := p.Allocate(); err != nil || got.String() != "255.255.255.255" {
		t.Fatalf("Allocate() = %v, %v", got, err)
	}
	if _, err := p.Allocate(); !errors.Is(err, ErrExhausted) {
		t.Fatalf("Allocate() error = %v, want ErrExhausted", err)
	}
}

func TestPoolReserve(t *testing.T) {
	p := mustPool(t, "172.30.1.0/24")
	addr := netip.MustParseAddr("172.30.1.10")
	if err := p.Reserve(addr); err != nil {
		t.Fatal(err)
	}
	if err := p.Reserve(addr); !errors.Is(err, ErrInUse) {
		t.Errorf("second Reserve error = %v, want ErrInUse", err)
	}
	if err := p.Reserve(netip.MustParseAddr("::ffff:172.30.1.10")); !errors.Is(err, ErrInUse) {
		t.Errorf("Reserve(mapped) error = %v, want ErrInUse", err)
	}
	for _, s := range []string{"172.30.1.0", "172.30.1.255", "172.30.0.10", "fd00::1"} {
		if err := p.Reserve(netip.MustParseAddr(s)); !errors.Is(err, ErrOutOfPool) {
			t.Errorf("Reserve(%s) error = %v, want ErrOutOfPool", s, err)
		}
	}
	// An allocated address cannot be reserved.
	got, err := p.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Reserve(got); !errors.Is(err, ErrInUse) {
		t.Errorf("Reserve(allocated) error = %v, want ErrInUse", err)
	}
}

func TestPoolRelease(t *testing.T) {
	p := mustPool(t, "172.30.1.0/24")
	addr := netip.MustParseAddr("172.30.1.10")
	if err := p.Release(addr); !errors.Is(err, ErrNotAllocated) {
		t.Errorf("Release(free) error = %v, want ErrNotAllocated", err)
	}
	if err := p.Release(netip.MustParseAddr("10.0.0.1")); !errors.Is(err, ErrOutOfPool) {
		t.Errorf("Release(outside) error = %v, want ErrOutOfPool", err)
	}
	if err := p.Reserve(addr); err != nil {
		t.Fatal(err)
	}
	if err := p.Release(addr); err != nil {
		t.Fatal(err)
	}
	if err := p.Release(addr); !errors.Is(err, ErrNotAllocated) {
		t.Errorf("double Release error = %v, want ErrNotAllocated", err)
	}
	if err := p.Reserve(addr); err != nil {
		t.Errorf("Reserve after Release: %v", err)
	}
}

func TestPoolConcurrent(t *testing.T) {
	p := mustPool(t, "10.1.0.0/24") // 254 usable addresses
	const workers = 16
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		seen = make(map[netip.Addr]bool)
	)
	for range workers {
		wg.Go(func() {
			for {
				a, err := p.Allocate()
				if errors.Is(err, ErrExhausted) {
					return
				}
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				if seen[a] {
					t.Errorf("address %v allocated twice", a)
				}
				seen[a] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(seen) != 254 {
		t.Fatalf("allocated %d addresses, want 254", len(seen))
	}
}
