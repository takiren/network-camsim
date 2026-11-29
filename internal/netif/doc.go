// Package netif manages the per-camera IP addresses used by the "ip"
// exposure mode (see docs/design.md, section 4.2).
//
// It has two parts:
//
//   - [Pool] hands out addresses from a camera IP pool (a CIDR such as
//     172.30.1.0/24). It is pure logic and works on every OS.
//   - [AliasManager] adds and removes those addresses as IP aliases on a
//     network interface (the equivalent of `ip addr add|del <ip>/<prefix>
//     dev <ifname>`). It uses netlink and only works on Linux; on other
//     operating systems [NewAliasManager] returns an error wrapping
//     [ErrUnsupported].
//
// Only IPv4 pools are supported.
package netif
