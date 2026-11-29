package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestValidateName(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{"entrance", true},
		{"gate-01", true},
		{"0cam", true},
		{"a", true},
		{"a--b", true},
		{"trailing-", true},
		{strings.Repeat("a", 63), true},
		{"", false},
		{strings.Repeat("a", 64), false},
		{"-lead", false},
		{"Gate", false},
		{"gate_01", false},
		{"gate.01", false},
		{"gate 01", false},
		{"gate/01", false},
		{"café", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateName(tt.name)
			if (err == nil) != tt.ok {
				t.Errorf("ValidateName(%q) error = %v, want ok=%v", tt.name, err, tt.ok)
			}
		})
	}
}

func TestExpandNames(t *testing.T) {
	seq := func(prefix string, width, from, to int) []string {
		var out []string
		for n := from; n <= to; n++ {
			out = append(out, fmt.Sprintf("%s-%0*d", prefix, width, n))
		}
		return out
	}
	tests := []struct {
		name    string
		spec    CameraSpec
		want    []string
		wantErr string
	}{
		{"no count", CameraSpec{Name: "entrance"}, []string{"entrance"}, ""},
		{"count 1", CameraSpec{Name: "gate", Count: ptr(1)}, []string{"gate-01"}, ""},
		{"count 9", CameraSpec{Name: "gate", Count: ptr(9)}, seq("gate", 2, 1, 9), ""},
		{"count 10", CameraSpec{Name: "gate", Count: ptr(10)}, seq("gate", 2, 1, 10), ""},
		{"count 99", CameraSpec{Name: "gate", Count: ptr(99)}, seq("gate", 2, 1, 99), ""},
		{"count 100 pads to 3", CameraSpec{Name: "gate", Count: ptr(100)}, seq("gate", 3, 1, 100), ""},
		{"count 1000 pads to 4", CameraSpec{Name: "g", Count: ptr(1000)}, seq("g", 4, 1, 1000), ""},
		{"invalid name", CameraSpec{Name: "Gate"}, nil, "must match"},
		{"invalid prefix with count", CameraSpec{Name: "", Count: ptr(2)}, nil, "must not be empty"},
		{"zero count", CameraSpec{Name: "gate", Count: ptr(0)}, nil, "count must be between"},
		{"too large count", CameraSpec{Name: "gate", Count: ptr(MaxCount + 1)}, nil, "count must be between"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ExpandNames(tt.spec)
			checkErr(t, err, tt.wantErr)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ExpandNames() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNextNames(t *testing.T) {
	tests := []struct {
		name     string
		existing []string
		prefix   string
		count    int
		want     []string
		wantErr  string
	}{
		{"no existing", nil, "cam", 3, []string{"cam-01", "cam-02", "cam-03"}, ""},
		{
			"continues after gate-10",
			[]string{"gate-01", "gate-02", "gate-03", "gate-04", "gate-05", "gate-06", "gate-07", "gate-08", "gate-09", "gate-10"},
			"gate", 10,
			[]string{"gate-11", "gate-12", "gate-13", "gate-14", "gate-15", "gate-16", "gate-17", "gate-18", "gate-19", "gate-20"},
			"",
		},
		{"continues after highest, ignoring gaps", []string{"gate-07", "gate-02"}, "gate", 2, []string{"gate-08", "gate-09"}, ""},
		{"recognizes any padding", []string{"gate-5", "gate-007"}, "gate", 1, []string{"gate-08"}, ""},
		{"width grows with last number", []string{"gate-98"}, "gate", 3, []string{"gate-099", "gate-100", "gate-101"}, ""},
		{"ignores other prefixes", []string{"gates-50", "door-50", "gat-50"}, "gate", 1, []string{"gate-01"}, ""},
		{"ignores non-numeric suffixes", []string{"gate-1a", "gate-", "gate", "gate-x-9", "gate-+5"}, "gate", 1, []string{"gate-01"}, ""},
		{"ignores deeper names", []string{"gate-1-05"}, "gate", 1, []string{"gate-01"}, ""},
		{"prefix with digits", []string{"cam-1-05", "cam-1"}, "cam-1", 1, []string{"cam-1-06"}, ""},
		{"zero is not counted as used", []string{"gate-00"}, "gate", 1, []string{"gate-01"}, ""},
		{"invalid prefix", nil, "Gate", 1, nil, "must match"},
		{"zero count", nil, "gate", 0, nil, "count must be between"},
		{"negative count", nil, "gate", -1, nil, "count must be between"},
		{"result too long", nil, strings.Repeat("a", 61), 1, nil, "longer than"},
		{"number overflow", []string{"gate-99999999999999999999"}, "gate", 1, nil, "number too large"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NextNames(tt.existing, tt.prefix, tt.count)
			checkErr(t, err, tt.wantErr)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("NextNames() = %v, want %v", got, tt.want)
			}
		})
	}
}

func checkErr(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Fatalf("unexpected error: %v", err)
	case want != "" && err == nil:
		t.Fatalf("error = nil, want %q", want)
	case want != "" && !strings.Contains(err.Error(), want):
		t.Fatalf("error = %q, want it to contain %q", err, want)
	}
}
