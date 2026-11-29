//go:build !linux

package netif

import (
	"fmt"
	"net/netip"
	"runtime"
)

// AliasManager adds and removes IP aliases inside a camera IP pool on one
// network interface. It is only implemented on Linux; on this OS
// [NewAliasManager] always fails and the methods return an error wrapping
// [ErrUnsupported]. See the Linux build for the full documentation.
type AliasManager struct{}

// NewAliasManager always returns an error wrapping [ErrUnsupported] on this
// OS (after validating pool like [NewPool]).
func NewAliasManager(ifname string, pool netip.Prefix) (*AliasManager, error) {
	if err := validatePool(pool); err != nil {
		return nil, err
	}
	return nil, unsupported(ifname)
}

// Add returns an error wrapping [ErrUnsupported].
func (*AliasManager) Add(netip.Prefix) error { return unsupported("") }

// Remove returns an error wrapping [ErrUnsupported].
func (*AliasManager) Remove(netip.Prefix) error { return unsupported("") }

// List returns an error wrapping [ErrUnsupported].
func (*AliasManager) List() ([]netip.Prefix, error) { return nil, unsupported("") }

// Cleanup returns an error wrapping [ErrUnsupported].
func (*AliasManager) Cleanup() ([]netip.Prefix, error) { return nil, unsupported("") }

func unsupported(ifname string) error {
	if ifname == "" {
		return fmt.Errorf("%w (running on %s)", ErrUnsupported, runtime.GOOS)
	}
	return fmt.Errorf("%w (running on %s, interface %q)", ErrUnsupported, runtime.GOOS, ifname)
}
