package netif

import (
	"fmt"
	"net/netip"
	"sync"
)

// Pool allocates IPv4 addresses from a CIDR. It is safe for concurrent use.
//
// Usable addresses: for prefixes up to /30, the network address (all host
// bits zero) and the broadcast address (all host bits one) are excluded,
// as they cannot be assigned to a host. For /31 (RFC 3021 point-to-point)
// and /32 every address in the prefix is usable.
type Pool struct {
	prefix netip.Prefix
	first  netip.Addr // lowest usable address
	last   netip.Addr // highest usable address

	mu    sync.Mutex
	inUse map[netip.Addr]struct{}
}

// NewPool returns an empty pool for prefix. The prefix must be IPv4 and
// must not have host bits set (e.g. 172.30.1.0/24, not 172.30.1.5/24).
func NewPool(prefix netip.Prefix) (*Pool, error) {
	if err := validatePool(prefix); err != nil {
		return nil, err
	}
	first, last := usableRange(prefix)
	return &Pool{
		prefix: prefix,
		first:  first,
		last:   last,
		inUse:  make(map[netip.Addr]struct{}),
	}, nil
}

// validatePool checks that prefix is a valid, canonical IPv4 CIDR.
func validatePool(prefix netip.Prefix) error {
	switch {
	case !prefix.IsValid():
		return fmt.Errorf("%w: %v", ErrInvalidPool, prefix)
	case !prefix.Addr().Is4():
		return fmt.Errorf("%w: %v: only IPv4 is supported", ErrInvalidPool, prefix)
	case prefix.Masked() != prefix:
		return fmt.Errorf("%w: %v has host bits set (did you mean %v?)", ErrInvalidPool, prefix, prefix.Masked())
	}
	return nil
}

// usableRange returns the lowest and highest usable address of a canonical
// IPv4 prefix, following the rule documented on [Pool].
func usableRange(prefix netip.Prefix) (first, last netip.Addr) {
	first = prefix.Addr()
	a := first.As4()
	hostBits := 32 - prefix.Bits()
	for i := 3; i >= 0 && hostBits > 0; i-- {
		n := min(hostBits, 8)
		a[i] |= byte(1<<n - 1)
		hostBits -= n
	}
	last = netip.AddrFrom4(a)
	if prefix.Bits() <= 30 {
		first, last = first.Next(), last.Prev()
	}
	return first, last
}

// Prefix returns the pool's CIDR.
func (p *Pool) Prefix() netip.Prefix { return p.prefix }

// Contains reports whether addr is a usable address of the pool.
func (p *Pool) Contains(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.Is4() && addr.Compare(p.first) >= 0 && addr.Compare(p.last) <= 0
}

// Allocate returns the lowest free address and marks it as in use.
// It returns an error wrapping [ErrExhausted] when no address is free.
func (p *Pool) Allocate() (netip.Addr, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for a := p.first; a.IsValid() && a.Compare(p.last) <= 0; a = a.Next() {
		if _, used := p.inUse[a]; !used {
			p.inUse[a] = struct{}{}
			return a, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("%w: %v", ErrExhausted, p.prefix)
}

// Reserve marks a specific address (e.g. a fixed IP from the config) as in
// use. It returns an error wrapping [ErrOutOfPool] if addr is not a usable
// address of the pool, or [ErrInUse] if it is already taken.
func (p *Pool) Reserve(addr netip.Addr) error {
	addr = addr.Unmap()
	if !p.Contains(addr) {
		return fmt.Errorf("%w: %v not usable in %v", ErrOutOfPool, addr, p.prefix)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, used := p.inUse[addr]; used {
		return fmt.Errorf("%w: %v", ErrInUse, addr)
	}
	p.inUse[addr] = struct{}{}
	return nil
}

// Release returns addr to the pool. It returns an error wrapping
// [ErrOutOfPool] or [ErrNotAllocated] if addr was not in use.
func (p *Pool) Release(addr netip.Addr) error {
	addr = addr.Unmap()
	if !p.Contains(addr) {
		return fmt.Errorf("%w: %v not usable in %v", ErrOutOfPool, addr, p.prefix)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, used := p.inUse[addr]; !used {
		return fmt.Errorf("%w: %v", ErrNotAllocated, addr)
	}
	delete(p.inUse, addr)
	return nil
}
