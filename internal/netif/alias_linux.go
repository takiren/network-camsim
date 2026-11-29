//go:build linux

package netif

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// labelSuffix is appended to the interface name to form the IFA_LABEL of
// the aliases this package adds (e.g. "eth0:cs"). The label lets Cleanup
// recognize aliases left behind by a previous run.
const labelSuffix = ":cs"

// maxLabelLen is the maximum IPv4 address label length (IFNAMSIZ - 1).
const maxLabelLen = 15

// dumpRetries is how many times an interrupted address dump is retried.
const dumpRetries = 5

// AliasManager adds and removes IP aliases inside a camera IP pool on one
// network interface. All operations only ever touch IPv4 addresses that are
// usable addresses of the pool (see [Pool]); addresses outside the pool are
// never modified.
//
// Operations are idempotent: adding an alias that already exists or removing
// one that does not exist succeeds. The interface is looked up by name on
// every call, so an AliasManager survives the interface being recreated.
//
// Choosing the alias prefix length: the kernel treats an address as a
// "secondary" of an earlier address with the same prefix length in the same
// subnet, and (unless net.ipv4.conf.<if>.promote_secondaries=1) deleting the
// primary also deletes all its secondaries. Use either /32 aliases, or the
// prefix length of the interface's own subnet (e.g. /16 for eth0 at
// 172.30.0.10/16, so the aliases become secondaries of the interface's
// address). Avoid using the pool's prefix length when the pool is not the
// interface's subnet: the first alias would become the primary of the others.
//
// An AliasManager is safe for concurrent use: its methods are serialized,
// so the check-then-modify steps inside them do not race with each other.
// Changes made to the interface by other processes are not serialized.
//
// The Linux implementation requires CAP_NET_ADMIN for Add, Remove and Cleanup.
type AliasManager struct {
	ifname string
	pool   *Pool // only used for Contains; never allocated from
	label  string

	mu sync.Mutex // serializes all netlink operations of the methods
}

// NewAliasManager returns a manager for aliases in pool on the interface
// named ifname. The interface must exist and its name must be at most 12
// characters long (the aliases are labeled "<ifname>:cs", and labels are
// limited to 15 characters). pool follows the same rules as [NewPool].
//
// Ownership is decided by the label alone: an address is managed by camsim
// if and only if it carries the "<ifname>:cs" label. If an address without
// that label (the interface's own address, a VIP added by another program,
// ...) lies inside pool, NewAliasManager returns an error wrapping
// [ErrPoolOverlap]: the pool must not hand out, and camsim must never
// remove, such an address.
func NewAliasManager(ifname string, pool netip.Prefix) (*AliasManager, error) {
	p, err := NewPool(pool)
	if err != nil {
		return nil, err
	}
	label := ifname + labelSuffix
	if len(label) > maxLabelLen {
		return nil, fmt.Errorf("netif: interface name %q is too long: aliases are labeled %q, "+
			"which exceeds the kernel's %d-character limit; use an interface name of at most %d characters",
			ifname, label, maxLabelLen, maxLabelLen-len(labelSuffix))
	}
	link, err := netlink.LinkByName(ifname)
	if err != nil {
		return nil, fmt.Errorf("netif: interface %q: %w", ifname, err)
	}
	m := &AliasManager{ifname: ifname, pool: p, label: label}
	addrs, err := addrList(link)
	if err != nil {
		return nil, fmt.Errorf("netif: list addresses of %s: %w", ifname, err)
	}
	for _, a := range addrs {
		if other := toPrefix(a); !m.isOwned(a) && pool.Contains(other.Addr()) {
			return nil, fmt.Errorf("%w: %s has address %v (label %q) inside the camera IP pool %v; "+
				"it is the interface's own address or was added by another program, and camsim never touches it. "+
				"Choose a pool that contains no existing address of the interface (e.g. a range Docker does not assign)",
				ErrPoolOverlap, ifname, other, a.Label, pool)
		}
	}
	return m, nil
}

// Add adds addr (e.g. 172.30.1.5/32) to the interface. addr.Addr() must be
// a usable address of the pool, otherwise an error wrapping [ErrOutOfPool]
// is returned. Adding an alias that already exists is not an error, unless
// the existing address is not managed by camsim (see [NewAliasManager]),
// in which case an error wrapping [ErrNotOwned]
// is returned. If the same IP address is already on the interface with a
// different prefix length, an error wrapping [ErrPrefixMismatch] is
// returned.
func (m *AliasManager) Add(addr netip.Prefix) error {
	if err := m.checkAlias(addr); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	link, err := m.link()
	if err != nil {
		return err
	}
	addrs, err := addrList(link)
	if err != nil {
		return fmt.Errorf("netif: list addresses of %s: %w", m.ifname, err)
	}
	if i := indexOf(addrs, addr); i >= 0 {
		if !m.isOwned(addrs[i]) {
			return fmt.Errorf("%w: %v already exists on %s", ErrNotOwned, addr, m.ifname)
		}
		return nil
	}
	if other, ok := sameIP(addrs, addr); ok {
		return fmt.Errorf("%w: cannot add %v to %s, %v is already there", ErrPrefixMismatch, addr, m.ifname, other)
	}
	a := &netlink.Addr{IPNet: prefixToIPNet(addr), Label: m.label}
	if err := netlink.AddrAdd(link, a); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("netif: add %v to %s: %w", addr, m.ifname, err)
	}
	return nil
}

// Remove removes addr from the interface. addr.Addr() must be a usable
// address of the pool, otherwise an error wrapping [ErrOutOfPool] is
// returned. Removing an alias whose IP address is not on the interface is
// not an error; if the IP address is there with a different prefix length,
// nothing is removed and an error wrapping [ErrPrefixMismatch] is returned.
//
// An address that is not managed by camsim (see [NewAliasManager]) is
// never removed: Remove returns an error wrapping [ErrNotOwned] instead.
//
// If addr is a primary address that has secondaries (see [AliasManager]),
// the kernel would delete them too, so Remove refuses and returns an error
// wrapping [ErrHasSecondaries].
func (m *AliasManager) Remove(addr netip.Prefix) error {
	if err := m.checkAlias(addr); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	link, err := m.link()
	if err != nil {
		return err
	}
	addrs, err := addrList(link)
	if err != nil {
		return fmt.Errorf("netif: list addresses of %s: %w", m.ifname, err)
	}
	i := indexOf(addrs, addr)
	if i < 0 {
		if other, ok := sameIP(addrs, addr); ok {
			return fmt.Errorf("%w: cannot remove %v from %s, found %v", ErrPrefixMismatch, addr, m.ifname, other)
		}
		return nil
	}
	if !m.isOwned(addrs[i]) {
		return fmt.Errorf("%w: refusing to remove %v from %s", ErrNotOwned, addr, m.ifname)
	}
	if s := secondariesOf(addrs, addrs[i]); len(s) > 0 {
		return fmt.Errorf("%w: removing %v from %s would also remove %v", ErrHasSecondaries, addr, m.ifname, s)
	}
	return m.del(link, addr)
}

// List returns the aliases currently on the interface that Cleanup would
// remove: IPv4 addresses that are usable addresses of the pool, excluding
// protected ones (see [AliasManager.Cleanup]).
func (m *AliasManager) List() ([]netip.Prefix, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	link, err := m.link()
	if err != nil {
		return nil, err
	}
	addrs, err := addrList(link)
	if err != nil {
		return nil, fmt.Errorf("netif: list addresses of %s: %w", m.ifname, err)
	}
	var out []netip.Prefix
	for _, a := range addrs {
		if m.isCandidate(a) {
			out = append(out, toPrefix(a))
		}
	}
	return out, nil
}

// Cleanup removes stale aliases inside the pool, typically left behind by
// a previous run that did not shut down cleanly. It returns the aliases it
// removed. It is meant to be called once at startup, before any Add.
//
// Cleanup only removes addresses that are inside the pool and carry
// camsim's label (see [NewAliasManager]); everything else is left alone.
// It also leaves alone a primary address whose removal would make the
// kernel also remove secondaries that camsim does not manage.
//
// Secondaries are removed before primaries so that removing a primary never
// cascades to an in-pool alias that was still to be processed.
func (m *AliasManager) Cleanup() ([]netip.Prefix, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	link, err := m.link()
	if err != nil {
		return nil, err
	}
	var removed []netip.Prefix
	for _, wantSecondary := range []bool{true, false} {
		addrs, err := addrList(link)
		if err != nil {
			return removed, fmt.Errorf("netif: list addresses of %s: %w", m.ifname, err)
		}
		for _, a := range addrs {
			if !m.isCandidate(a) || isSecondary(a) != wantSecondary {
				continue
			}
			if len(secondariesOf(addrs, a)) > 0 {
				// Only secondaries camsim does not manage can remain here.
				continue
			}
			p := toPrefix(a)
			if err := m.del(link, p); err != nil {
				return removed, err
			}
			removed = append(removed, p)
		}
	}
	return removed, nil
}

// checkAlias validates an alias passed to Add or Remove.
func (m *AliasManager) checkAlias(addr netip.Prefix) error {
	if !addr.IsValid() || !addr.Addr().Is4() || !m.pool.Contains(addr.Addr()) {
		return fmt.Errorf("%w: %v not usable in %v", ErrOutOfPool, addr, m.pool.Prefix())
	}
	return nil
}

// isCandidate reports whether a is an in-pool alias that Cleanup may remove.
func (m *AliasManager) isCandidate(a netlink.Addr) bool {
	p := toPrefix(a)
	return p.IsValid() && m.pool.Contains(p.Addr()) && m.isOwned(a)
}

// isOwned reports whether a was added by camsim, i.e. carries its label.
// The kernel keeps the label when a secondary is promoted to primary.
func (m *AliasManager) isOwned(a netlink.Addr) bool { return a.Label == m.label }

func (m *AliasManager) link() (netlink.Link, error) {
	link, err := netlink.LinkByName(m.ifname)
	if err != nil {
		return nil, fmt.Errorf("netif: interface %q: %w", m.ifname, err)
	}
	return link, nil
}

func (m *AliasManager) del(link netlink.Link, addr netip.Prefix) error {
	err := netlink.AddrDel(link, &netlink.Addr{IPNet: prefixToIPNet(addr)})
	if err != nil && !errors.Is(err, unix.EADDRNOTAVAIL) {
		return fmt.Errorf("netif: remove %v from %s: %w", addr, m.ifname, err)
	}
	return nil
}

// addrList returns the IPv4 addresses of link, retrying interrupted dumps.
func addrList(link netlink.Link) ([]netlink.Addr, error) {
	var err error
	for range dumpRetries {
		var addrs []netlink.Addr
		addrs, err = netlink.AddrList(link, netlink.FAMILY_V4)
		if !errors.Is(err, netlink.ErrDumpInterrupted) {
			return addrs, err
		}
	}
	return nil, err
}

// indexOf returns the index of the address equal to p (same IP and prefix
// length) in addrs, or -1.
func indexOf(addrs []netlink.Addr, p netip.Prefix) int {
	return slices.IndexFunc(addrs, func(a netlink.Addr) bool { return toPrefix(a) == p })
}

// sameIP returns an address in addrs with the same IP as p but a different
// prefix length.
func sameIP(addrs []netlink.Addr, p netip.Prefix) (netip.Prefix, bool) {
	for _, a := range addrs {
		if q := toPrefix(a); q.Addr() == p.Addr() && q.Bits() != p.Bits() {
			return q, true
		}
	}
	return netip.Prefix{}, false
}

func isSecondary(a netlink.Addr) bool { return a.Flags&unix.IFA_F_SECONDARY != 0 }

// secondariesOf returns the secondaries of a if a is a primary address: the
// secondary addresses with the same prefix length in a's subnet.
func secondariesOf(addrs []netlink.Addr, a netlink.Addr) []netip.Prefix {
	if isSecondary(a) {
		return nil
	}
	pa := toPrefix(a)
	var out []netip.Prefix
	for _, b := range addrs {
		pb := toPrefix(b)
		if isSecondary(b) && pb.Bits() == pa.Bits() && pa.Masked().Contains(pb.Addr()) {
			out = append(out, pb)
		}
	}
	return out
}

// toPrefix converts a netlink address to a netip.Prefix such as
// 172.30.1.5/24. It returns the zero Prefix if a is not IPv4.
func toPrefix(a netlink.Addr) netip.Prefix {
	if a.IPNet == nil {
		return netip.Prefix{}
	}
	ip, ok := netip.AddrFromSlice(a.IP)
	if !ok {
		return netip.Prefix{}
	}
	ones, bits := a.Mask.Size()
	ip = ip.Unmap()
	if !ip.Is4() || bits != 32 {
		return netip.Prefix{}
	}
	return netip.PrefixFrom(ip, ones)
}

func prefixToIPNet(p netip.Prefix) *net.IPNet {
	return &net.IPNet{
		IP:   net.IP(p.Addr().AsSlice()),
		Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen()),
	}
}
