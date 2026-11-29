package config

import (
	"regexp"
	"testing"
)

func TestIdentifiers(t *testing.T) {
	tests := []struct {
		name    string
		fn      func(string) string
		pattern string
	}{
		{"SerialNumber", SerialNumber, `^CS-[0-9A-F]{12}$`},
		{"HardwareID", HardwareID, `^HW-[0-9A-F]{8}$`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			re := regexp.MustCompile(tt.pattern)
			seen := map[string]string{}
			for _, cam := range []string{"entrance", "gate-01", "gate-02", "back-door", "a"} {
				got := tt.fn(cam)
				if !re.MatchString(got) {
					t.Errorf("%s(%q) = %q, want match %s", tt.name, cam, got, tt.pattern)
				}
				if again := tt.fn(cam); again != got {
					t.Errorf("%s(%q) not deterministic: %q then %q", tt.name, cam, got, again)
				}
				if other, dup := seen[got]; dup {
					t.Errorf("%s(%q) = %s(%q) = %q", tt.name, cam, tt.name, other, got)
				}
				seen[got] = cam
			}
		})
	}
}

// TestIdentifiersStable pins the values so an accidental change of the
// derivation (which would change every camera's identity) is caught.
func TestIdentifiersStable(t *testing.T) {
	if got, want := SerialNumber("entrance"), "CS-32C4EB526AE7"; got != want {
		t.Errorf("SerialNumber(entrance) = %q, want %q", got, want)
	}
	if got, want := HardwareID("entrance"), "HW-E865F333"; got != want {
		t.Errorf("HardwareID(entrance) = %q, want %q", got, want)
	}
}
