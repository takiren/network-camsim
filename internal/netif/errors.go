package netif

import "errors"

// Errors returned by [Pool] and [AliasManager]. Use [errors.Is] to test for
// them; the returned errors carry additional context.
var (
	// ErrInvalidPool means the pool prefix is not a usable IPv4 CIDR.
	ErrInvalidPool = errors.New("netif: invalid pool")
	// ErrOutOfPool means an address is not a usable address of the pool.
	ErrOutOfPool = errors.New("netif: address is not in the pool")
	// ErrInUse means an address is already allocated or reserved.
	ErrInUse = errors.New("netif: address already in use")
	// ErrNotAllocated means an address being released is not allocated.
	ErrNotAllocated = errors.New("netif: address is not allocated")
	// ErrExhausted means the pool has no free address left.
	ErrExhausted = errors.New("netif: pool exhausted")
	// ErrUnsupported means IP alias management is not available on this OS.
	ErrUnsupported = errors.New("netif: IP alias management is only supported on Linux")
	// ErrHasSecondaries means removing an alias would make the kernel also
	// remove other addresses (its secondaries). See [AliasManager.Remove].
	ErrHasSecondaries = errors.New("netif: alias is a primary address with secondaries")
	// ErrNotOwned means an address on the interface was not added by this
	// package (it looks like the interface's own address), so it is left
	// alone.
	ErrNotOwned = errors.New("netif: address is not an alias managed by camsim")
	// ErrPoolOverlap means the camera IP pool contains an address of the
	// interface itself.
	ErrPoolOverlap = errors.New("netif: camera IP pool overlaps the interface's own address")
	// ErrPrefixMismatch means the IP address of an alias is on the
	// interface, but with a different prefix length.
	ErrPrefixMismatch = errors.New("netif: address exists with a different prefix length")
)
