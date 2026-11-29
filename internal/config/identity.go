package config

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// SerialNumber returns the default serial number of the camera named name.
// It is derived deterministically from the name, so it is stable across
// restarts, e.g. "CS-1A2B3C4D5E6F".
func SerialNumber(name string) string {
	return "CS-" + digest("serial", name, 6)
}

// HardwareID returns the default hardware ID of the camera named name.
// It is derived deterministically from the name, e.g. "HW-1A2B3C4D".
func HardwareID(name string) string {
	return "HW-" + digest("hardware-id", name, 4)
}

// digest returns the first n bytes of SHA-256(domain + ":" + name) as
// upper-case hex. The domain keeps the identifiers independent of each other.
func digest(domain, name string, n int) string {
	sum := sha256.Sum256([]byte(domain + ":" + name))
	return strings.ToUpper(hex.EncodeToString(sum[:n]))
}
