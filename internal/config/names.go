package config

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// MaxNameLength is the maximum length of a camera or source name. Names are
// used as DNS-style labels, so they follow the 63-character label limit.
const MaxNameLength = 63

// MaxCount is the upper bound accepted for a camera's count. It guards against
// typos that would otherwise expand into an absurd number of cameras.
const MaxCount = 65536

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// ValidateName reports whether name is a valid camera or source name:
// it must match [a-z0-9][a-z0-9-]* and be at most MaxNameLength bytes long,
// so it can be used as-is in URL paths and host names.
func ValidateName(name string) error {
	if name == "" {
		return fmt.Errorf("name must not be empty")
	}
	if len(name) > MaxNameLength {
		return fmt.Errorf("name %q is longer than %d characters", name, MaxNameLength)
	}
	if !nameRE.MatchString(name) {
		return fmt.Errorf("name %q must match [a-z0-9][a-z0-9-]*", name)
	}
	return nil
}

// ExpandNames returns the camera names a spec expands to. Without count it is
// just spec.Name; with count it is "<name>-01" .. "<name>-<count>", zero-padded
// to max(2, digits of count).
func ExpandNames(spec CameraSpec) ([]string, error) {
	if spec.Count == nil {
		if err := ValidateName(spec.Name); err != nil {
			return nil, err
		}
		return []string{spec.Name}, nil
	}
	return NextNames(nil, spec.Name, *spec.Count)
}

// NextNames returns count new names "<prefix>-<NN>" that continue after the
// highest number already used by a name of that form in existing. For example,
// with existing gate-01..gate-10 and count 10 it returns gate-11..gate-20.
// With no matching existing names numbering starts at 1, which makes it
// identical to the count expansion of the configuration file.
//
// Numbers are zero-padded to max(2, digits of the last generated number).
// Existing names with any padding (gate-5, gate-005) are recognized.
func NextNames(existing []string, prefix string, count int) ([]string, error) {
	if err := ValidateName(prefix); err != nil {
		return nil, err
	}
	if count < 1 || count > MaxCount {
		return nil, fmt.Errorf("count must be between 1 and %d, got %d", MaxCount, count)
	}

	start := 1
	head := prefix + "-"
	for _, name := range existing {
		digits, ok := strings.CutPrefix(name, head)
		if !ok || digits == "" || strings.Trim(digits, "0123456789") != "" {
			continue
		}
		n, err := strconv.Atoi(digits)
		if err != nil || n > math.MaxInt-MaxCount {
			return nil, fmt.Errorf("cannot continue numbering after %q: number too large", name)
		}
		if n >= start {
			start = n + 1
		}
	}

	last := start + count - 1
	width := max(2, len(strconv.Itoa(last)))
	names := make([]string, 0, count)
	for n := start; n <= last; n++ {
		name := fmt.Sprintf("%s-%0*d", prefix, width, n)
		if err := ValidateName(name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, nil
}
