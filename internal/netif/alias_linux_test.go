//go:build linux

package netif

import (
	"errors"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// privilegedEnv enables the tests that create dummy interfaces and modify
// their addresses. They need CAP_NET_ADMIN, e.g.:
//
//	go test -c -o netif.test ./internal/netif
//	sudo CAMSIM_NETIF_PRIVILEGED=1 ./netif.test -test.v
const privilegedEnv = "CAMSIM_NETIF_PRIVILEGED"

var testPool = netip.MustParsePrefix("172.30.1.0/24")

func TestToPrefix(t *testing.T) {
	for _, s := range []string{"172.30.1.5/24", "10.0.0.1/32", "172.30.0.10/16"} {
		want := netip.MustParsePrefix(s)
		a := netlink.Addr{IPNet: prefixToIPNet(want)}
		if got := toPrefix(a); got != want {
			t.Errorf("toPrefix(prefixToIPNet(%v)) = %v", want, got)
		}
	}
	v6 := netip.MustParsePrefix("fd00::1/64")
	if got := toPrefix(netlink.Addr{IPNet: prefixToIPNet(v6)}); got.IsValid() {
		t.Errorf("toPrefix(IPv6) = %v, want invalid", got)
	}
	if got := toPrefix(netlink.Addr{}); got.IsValid() {
		t.Errorf("toPrefix(nil) = %v, want invalid", got)
	}
}

func TestSecondariesOf(t *testing.T) {
	mk := func(s string, secondary bool) netlink.Addr {
		a := netlink.Addr{IPNet: prefixToIPNet(netip.MustParsePrefix(s))}
		if secondary {
			a.Flags = unix.IFA_F_SECONDARY
		}
		return a
	}
	addrs := []netlink.Addr{
		mk("172.30.0.10/16", false),
		mk("172.30.1.5/16", true),
		mk("172.30.1.6/24", false),
		mk("172.30.1.7/24", true),
		mk("10.0.0.1/16", true), // different subnet
	}
	got := secondariesOf(addrs, addrs[0])
	if want := []netip.Prefix{netip.MustParsePrefix("172.30.1.5/16")}; !slices.Equal(got, want) {
		t.Errorf("secondariesOf(%v) = %v, want %v", addrs[0], got, want)
	}
	got = secondariesOf(addrs, addrs[2])
	if want := []netip.Prefix{netip.MustParsePrefix("172.30.1.7/24")}; !slices.Equal(got, want) {
		t.Errorf("secondariesOf(%v) = %v, want %v", addrs[2], got, want)
	}
	if got := secondariesOf(addrs, addrs[1]); got != nil {
		t.Errorf("secondariesOf(secondary) = %v, want nil", got)
	}
}

func TestNewAliasManagerErrors(t *testing.T) {
	if _, err := NewAliasManager("lo", netip.MustParsePrefix("172.30.1.1/24")); !errors.Is(err, ErrInvalidPool) {
		t.Errorf("bad pool: error = %v, want ErrInvalidPool", err)
	}
	if _, err := NewAliasManager("camsim-nonexist", testPool); err == nil {
		t.Errorf("missing interface: error = nil")
	}
	m, err := NewAliasManager("lo", testPool)
	if err != nil {
		t.Fatalf("NewAliasManager(lo): %v", err)
	}
	if m.label != "lo:cs" {
		t.Errorf("label = %q, want lo:cs", m.label)
	}
	if _, err := NewAliasManager("abcdefghijklm", testPool); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("13-character interface name: error = %v, want \"too long\"", err)
	}
	// Validation happens before any netlink call, so no privileges needed.
	for _, s := range []string{"172.30.2.1/32", "172.30.1.0/24", "172.30.1.255/32", "172.30.0.10/16"} {
		p := netip.MustParsePrefix(s)
		if err := m.Add(p); !errors.Is(err, ErrOutOfPool) {
			t.Errorf("Add(%v) error = %v, want ErrOutOfPool", p, err)
		}
		if err := m.Remove(p); !errors.Is(err, ErrOutOfPool) {
			t.Errorf("Remove(%v) error = %v, want ErrOutOfPool", p, err)
		}
	}
	if err := m.Add(netip.Prefix{}); !errors.Is(err, ErrOutOfPool) {
		t.Errorf("Add(zero) error = %v, want ErrOutOfPool", err)
	}
}

// requirePrivileged skips unless privilegedEnv is set. When it is set the
// test must be able to run, so missing privileges are a failure, not a skip.
func requirePrivileged(t *testing.T) {
	t.Helper()
	if os.Getenv(privilegedEnv) != "1" {
		t.Skipf("set %s=1 (and run with CAP_NET_ADMIN) to run", privilegedEnv)
	}
}

// newDummy creates an up dummy interface named name with the given raw
// addresses (added without a label) and deletes it when the test ends.
func newDummy(t *testing.T, name string, addrs ...string) netlink.Link {
	t.Helper()
	if l, err := netlink.LinkByName(name); err == nil {
		_ = netlink.LinkDel(l) // leftover from an aborted run
	}
	if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}); err != nil {
		t.Fatalf("create dummy %s: %v", name, err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := netlink.LinkDel(link); err != nil {
			t.Errorf("delete dummy %s: %v", name, err)
		}
	})
	if err := netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	for _, s := range addrs {
		rawAdd(t, link, s)
	}
	return link
}

func rawAdd(t *testing.T, link netlink.Link, s string) {
	t.Helper()
	rawAddLabel(t, link, s, "")
}

// rawAddLabel adds s with the given label directly via netlink, bypassing
// AliasManager (e.g. to simulate aliases left behind by a previous run).
func rawAddLabel(t *testing.T, link netlink.Link, s, label string) {
	t.Helper()
	a := &netlink.Addr{IPNet: prefixToIPNet(netip.MustParsePrefix(s)), Label: label}
	if err := netlink.AddrAdd(link, a); err != nil {
		t.Fatalf("add %s: %v", s, err)
	}
}

// linkAddrs returns the sorted IPv4 addresses of link as strings.
func linkAddrs(t *testing.T, link netlink.Link) []string {
	t.Helper()
	addrs, err := addrList(link)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range addrs {
		out = append(out, toPrefix(a).String())
	}
	slices.Sort(out)
	return out
}

func sortedStrings(ps []netip.Prefix) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.String())
	}
	slices.Sort(out)
	return out
}

func wantAddrs(t *testing.T, link netlink.Link, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := linkAddrs(t, link); !slices.Equal(got, want) {
		t.Fatalf("addresses on %s:\n got  %v\n want %v", link.Attrs().Name, got, want)
	}
}

func TestAliasAddRemovePrivileged(t *testing.T) {
	requirePrivileged(t)
	const primary = "172.30.0.10/16"
	link := newDummy(t, "csimtest0", primary)
	m, err := NewAliasManager("csimtest0", testPool)
	if err != nil {
		t.Fatal(err)
	}

	a32 := netip.MustParsePrefix("172.30.1.5/32")
	a16 := netip.MustParsePrefix("172.30.1.6/16")
	for range 2 { // second round checks idempotency
		if err := m.Add(a32); err != nil {
			t.Fatalf("Add(%v): %v", a32, err)
		}
		if err := m.Add(a16); err != nil {
			t.Fatalf("Add(%v): %v", a16, err)
		}
	}
	wantAddrs(t, link, primary, a32.String(), a16.String())

	// Aliases carry our label.
	addrs, err := addrList(link)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if p := toPrefix(a); p == a32 || p == a16 {
			if a.Label != "csimtest0:cs" {
				t.Errorf("label of %v = %q, want csimtest0:cs", p, a.Label)
			}
		}
	}

	got, err := m.List()
	if err != nil {
		t.Fatal(err)
	}
	if want := sortedStrings([]netip.Prefix{a32, a16}); !slices.Equal(sortedStrings(got), want) {
		t.Errorf("List() = %v, want %v", got, want)
	}

	for range 2 {
		if err := m.Remove(a32); err != nil {
			t.Fatalf("Remove(%v): %v", a32, err)
		}
	}
	wantAddrs(t, link, primary, a16.String())

	// Same IP, different prefix length: reported, nothing changes.
	mismatch := netip.MustParsePrefix("172.30.1.6/32")
	if err := m.Remove(mismatch); !errors.Is(err, ErrPrefixMismatch) {
		t.Errorf("Remove(%v) error = %v, want ErrPrefixMismatch", mismatch, err)
	}
	if err := m.Add(mismatch); !errors.Is(err, ErrPrefixMismatch) {
		t.Errorf("Add(%v) error = %v, want ErrPrefixMismatch", mismatch, err)
	}
	wantAddrs(t, link, primary, a16.String())

	if err := m.Remove(a16); err != nil {
		t.Fatal(err)
	}
	wantAddrs(t, link, primary)
}

func TestAliasCleanupPrivileged(t *testing.T) {
	requirePrivileged(t)
	const label = "csimtest1:cs"
	link := newDummy(t, "csimtest1",
		"172.30.0.10/16", // interface's own address (outside the pool)
		"172.30.2.7/16",  // unrelated secondary outside the pool
	)
	m, err := NewAliasManager("csimtest1", testPool)
	if err != nil {
		t.Fatal(err)
	}
	// Unlabeled addresses inside the pool appearing after startup (e.g. a
	// VIP added by another program) are not ours, primary or secondary.
	rawAdd(t, link, "172.30.1.6/16") // secondary of 172.30.0.10/16
	rawAdd(t, link, "172.30.1.9/28") // primary
	// Stale labeled aliases, as if left behind by a previous run.
	for _, s := range []string{"172.30.1.5/32", "172.30.1.20/24"} {
		if err := m.Add(netip.MustParsePrefix(s)); err != nil {
			t.Fatal(err)
		}
	}
	rawAddLabel(t, link, "172.30.1.21/24", label) // secondary of 172.30.1.20/24
	rawAddLabel(t, link, "172.30.1.7/16", label)  // secondary of 172.30.0.10/16
	// A labeled primary with an unlabeled secondary: removing the primary
	// would make the kernel remove the secondary too, so both stay.
	rawAddLabel(t, link, "172.30.1.32/28", label)
	rawAdd(t, link, "172.30.1.33/28")

	removed, err := m.Cleanup()
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	wantRemoved := []string{"172.30.1.20/24", "172.30.1.21/24", "172.30.1.5/32", "172.30.1.7/16"}
	slices.Sort(wantRemoved)
	if got := sortedStrings(removed); !slices.Equal(got, wantRemoved) {
		t.Errorf("Cleanup removed %v, want %v", got, wantRemoved)
	}
	wantAddrs(t, link, "172.30.0.10/16", "172.30.2.7/16", "172.30.1.6/16", "172.30.1.9/28",
		"172.30.1.32/28", "172.30.1.33/28")

	// Idempotent.
	removed, err = m.Cleanup()
	if err != nil || len(removed) != 0 {
		t.Fatalf("second Cleanup = %v, %v; want nothing removed", removed, err)
	}
}

func TestAliasNoCascadePrivileged(t *testing.T) {
	requirePrivileged(t)
	// No address on the interface yet, so the alias becomes the primary of
	// 172.30.0.0/16 and the camsim address added afterwards its secondary.
	link := newDummy(t, "csimtest2")
	m, err := NewAliasManager("csimtest2", testPool)
	if err != nil {
		t.Fatal(err)
	}
	alias := netip.MustParsePrefix("172.30.1.1/16")
	if err := m.Add(alias); err != nil {
		t.Fatal(err)
	}
	rawAdd(t, link, "172.30.0.10/16")

	if err := m.Remove(alias); !errors.Is(err, ErrHasSecondaries) {
		t.Errorf("Remove(primary) error = %v, want ErrHasSecondaries", err)
	}
	removed, err := m.Cleanup()
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Errorf("Cleanup removed %v, want nothing (would cascade)", removed)
	}
	wantAddrs(t, link, "172.30.0.10/16", "172.30.1.1/16")
}

func TestAliasInterfaceGonePrivileged(t *testing.T) {
	requirePrivileged(t)
	const name = "csimtest3"
	if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}); err != nil {
		t.Fatalf("create dummy %s: %v", name, err)
	}
	t.Cleanup(func() {
		if l, err := netlink.LinkByName(name); err == nil {
			_ = netlink.LinkDel(l)
		}
	})
	m, err := NewAliasManager(name, testPool)
	if err != nil {
		t.Fatal(err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkDel(link); err != nil {
		t.Fatal(err)
	}
	err = m.Add(netip.MustParsePrefix("172.30.1.5/32"))
	if err == nil || !strings.Contains(err.Error(), name) {
		t.Errorf("Add on deleted interface error = %v", err)
	}
}

func TestAliasPoolOverlapPrivileged(t *testing.T) {
	requirePrivileged(t)
	newDummy(t, "csimtest4", "172.30.1.10/16")
	_, err := NewAliasManager("csimtest4", testPool)
	if !errors.Is(err, ErrPoolOverlap) {
		t.Fatalf("NewAliasManager error = %v, want ErrPoolOverlap", err)
	}
	if !strings.Contains(err.Error(), "172.30.1.10/16") {
		t.Errorf("error %q does not name the overlapping address", err)
	}

	// Unlabeled secondaries inside the pool overlap too: e.g. a keepalived
	// VIP next to the interface's own address.
	link := newDummy(t, "csimtest5", "192.168.1.10/24", "192.168.1.50/24")
	_, err = NewAliasManager("csimtest5", netip.MustParsePrefix("192.168.1.48/28"))
	if !errors.Is(err, ErrPoolOverlap) {
		t.Fatalf("NewAliasManager with in-pool VIP: error = %v, want ErrPoolOverlap", err)
	}
	if !strings.Contains(err.Error(), "192.168.1.50/24") {
		t.Errorf("error %q does not name the overlapping address", err)
	}
	wantAddrs(t, link, "192.168.1.10/24", "192.168.1.50/24")

	// Labeled aliases from a previous run are not an overlap.
	link = newDummy(t, "csimtest8", "172.30.0.10/16")
	rawAddLabel(t, link, "172.30.1.10/16", "csimtest8:cs")
	if _, err := NewAliasManager("csimtest8", testPool); err != nil {
		t.Fatalf("NewAliasManager with stale labeled alias: %v", err)
	}
}

func TestAliasNotOwnedPrivileged(t *testing.T) {
	requirePrivileged(t)
	link := newDummy(t, "csimtest6", "172.30.0.10/16")
	m, err := NewAliasManager("csimtest6", testPool)
	if err != nil {
		t.Fatal(err)
	}
	// Addresses that are not ours show up after startup: an unlabeled
	// primary and an unlabeled secondary (of 172.30.0.10/16).
	foreign := netip.MustParsePrefix("172.30.1.10/24")
	foreignSecondary := netip.MustParsePrefix("172.30.1.11/16")
	rawAdd(t, link, foreign.String())
	rawAdd(t, link, foreignSecondary.String())

	for _, f := range []netip.Prefix{foreign, foreignSecondary} {
		if err := m.Remove(f); !errors.Is(err, ErrNotOwned) {
			t.Errorf("Remove(%v) error = %v, want ErrNotOwned", f, err)
		}
		if err := m.Add(f); !errors.Is(err, ErrNotOwned) {
			t.Errorf("Add(%v) error = %v, want ErrNotOwned", f, err)
		}
	}
	if got, err := m.List(); err != nil || len(got) != 0 {
		t.Errorf("List() = %v, %v; want nothing", got, err)
	}
	wantAddrs(t, link, "172.30.0.10/16", foreign.String(), foreignSecondary.String())

	// Our own alias in the same state is fine.
	ours := netip.MustParsePrefix("172.30.1.20/32")
	if err := m.Add(ours); err != nil {
		t.Fatal(err)
	}
	if err := m.Add(ours); err != nil {
		t.Errorf("Add(ours) again: %v", err)
	}
	if err := m.Remove(ours); err != nil {
		t.Errorf("Remove(ours): %v", err)
	}
	wantAddrs(t, link, "172.30.0.10/16", foreign.String(), foreignSecondary.String())
}

// TestAliasConcurrentPrivileged checks that concurrent calls do not break
// anything: the final state is correct and -race reports nothing. It does
// not reliably detect a missing mutex, since the individual netlink
// operations are idempotent and the racy windows are hard to hit.
func TestAliasConcurrentPrivileged(t *testing.T) {
	requirePrivileged(t)
	const primary = "172.30.0.10/16"
	link := newDummy(t, "csimtest7", primary)
	m, err := NewAliasManager("csimtest7", testPool)
	if err != nil {
		t.Fatal(err)
	}

	// Half /32 aliases, half /16 secondaries of the primary address.
	var aliases []netip.Prefix
	for i := 1; i <= 64; i++ {
		bits := 32
		if i%2 == 0 {
			bits = 16
		}
		aliases = append(aliases, netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 30, 1, byte(i)}), bits))
	}

	// run calls op for every alias, several times each, from many
	// goroutines, while List runs concurrently.
	run := func(name string, op func(netip.Prefix) error) {
		t.Helper()
		var wg sync.WaitGroup
		for range 3 {
			for _, a := range aliases {
				wg.Go(func() {
					if err := op(a); err != nil {
						t.Errorf("%s(%v): %v", name, a, err)
					}
				})
			}
			wg.Go(func() {
				if _, err := m.List(); err != nil {
					t.Errorf("List: %v", err)
				}
			})
		}
		wg.Wait()
	}

	run("Add", m.Add)
	want := []string{primary}
	for _, a := range aliases {
		want = append(want, a.String())
	}
	wantAddrs(t, link, want...)

	run("Remove", m.Remove)
	wantAddrs(t, link, primary)
}
