//go:build !linux

package netif

import (
	"errors"
	"net/netip"
	"testing"
)

func TestAliasManagerUnsupported(t *testing.T) {
	pool := netip.MustParsePrefix("172.30.1.0/24")
	if _, err := NewAliasManager("eth0", pool); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("NewAliasManager error = %v, want ErrUnsupported", err)
	}
	if _, err := NewAliasManager("eth0", netip.MustParsePrefix("172.30.1.1/24")); !errors.Is(err, ErrInvalidPool) {
		t.Fatalf("NewAliasManager(bad pool) error = %v, want ErrInvalidPool", err)
	}
	var m *AliasManager
	alias := netip.MustParsePrefix("172.30.1.5/32")
	if err := m.Add(alias); !errors.Is(err, ErrUnsupported) {
		t.Errorf("Add error = %v", err)
	}
	if err := m.Remove(alias); !errors.Is(err, ErrUnsupported) {
		t.Errorf("Remove error = %v", err)
	}
	if _, err := m.List(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("List error = %v", err)
	}
	if _, err := m.Cleanup(); !errors.Is(err, ErrUnsupported) {
		t.Errorf("Cleanup error = %v", err)
	}
}
