package media

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

const (
	fixture        = "testdata/160x120_15fps_gop15.h264"
	fixtureBFrames = "testdata/160x120_bframes.h264"
	fixtureSlices4 = "testdata/160x120_slices4.h264"
	fixtureInterl  = "testdata/160x120_interlaced.h264"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func loadFixture(t *testing.T) *Stream {
	t.Helper()
	s, err := Load(fixture)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	return s
}

// fixtureNALUs returns the NAL units of the main fixture.
func fixtureNALUs(t *testing.T) [][]byte {
	t.Helper()
	nalus, err := splitAnnexB(readFixture(t, fixture))
	if err != nil {
		t.Fatal(err)
	}
	return nalus
}

func annexB(t *testing.T, nalus [][]byte) []byte {
	t.Helper()
	b, err := h264.AnnexB(nalus).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func naluType(n []byte) h264.NALUType { return h264.NALUType(n[0] & 0x1f) }

func TestLoadFixture(t *testing.T) {
	s := loadFixture(t)

	want := Info{
		Codec: CodecH264,
		Width: 160, Height: 120,
		ProfileIDC: 77, Constraints: s.SPS()[2], LevelIDC: 10,
		GOPSize: 15, Frames: 30,
	}
	if got := s.Info(); got != want {
		t.Errorf("Info() = %+v, want %+v", got, want)
	}
	if got := s.Info().ProfileName(); got != "Main" {
		t.Errorf("ProfileName() = %q, want Main", got)
	}
	if got := s.Info().ProfileLevelID(); got[:2] != "4d" || got[4:] != "0a" {
		t.Errorf("ProfileLevelID() = %q, want 4d..0a", got)
	}
	if naluType(s.SPS()) != h264.NALUTypeSPS {
		t.Errorf("SPS() has type %v", naluType(s.SPS()))
	}
	if naluType(s.PPS()) != h264.NALUTypePPS {
		t.Errorf("PPS() has type %v", naluType(s.PPS()))
	}

	for i, au := range s.aus {
		if wantIDR := i%15 == 0; au.idr != wantIDR {
			t.Errorf("au[%d].idr = %v, want %v", i, au.idr, wantIDR)
		}
		var slices int
		for _, n := range au.nalus {
			switch naluType(n) {
			case h264.NALUTypeIDR, h264.NALUTypeNonIDR:
				slices++
			case h264.NALUTypeAccessUnitDelimiter:
				t.Errorf("au[%d] contains an AUD", i)
			}
		}
		if cap(au.nalus) != len(au.nalus) {
			t.Errorf("au[%d]: cap(nalus) = %d, want %d", i, cap(au.nalus), len(au.nalus))
		}
		if slices != 1 {
			t.Errorf("au[%d] has %d slices, want 1", i, slices)
		}
		if au.idr {
			if naluType(au.nalus[0]) != h264.NALUTypeSPS || naluType(au.nalus[1]) != h264.NALUTypePPS {
				t.Errorf("IDR au[%d] does not start with SPS, PPS", i)
			}
		}
	}
}

func TestParseAddsParameterSetsToIDR(t *testing.T) {
	// Keep SPS/PPS only in the first access unit; later IDRs get them
	// inserted.
	var nalus [][]byte
	seenSlice := false
	for _, n := range fixtureNALUs(t) {
		switch naluType(n) {
		case h264.NALUTypeSPS, h264.NALUTypePPS:
			if seenSlice {
				continue
			}
		case h264.NALUTypeIDR, h264.NALUTypeNonIDR:
			seenSlice = true
		}
		nalus = append(nalus, n)
	}
	s, err := Parse(annexB(t, nalus))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	au := s.aus[15]
	if !au.idr {
		t.Fatal("au[15] is not IDR")
	}
	if !bytes.Equal(au.nalus[0], s.SPS()) || !bytes.Equal(au.nalus[1], s.PPS()) {
		t.Error("SPS/PPS not prepended to IDR au[15]")
	}
}

func countSlices(au accessUnit) int {
	var n int
	for _, nalu := range au.nalus {
		if t := naluType(nalu); t == h264.NALUTypeIDR || t == h264.NALUTypeNonIDR {
			n++
		}
	}
	return n
}

func TestParseMultiSlice(t *testing.T) {
	s, err := Load(fixtureSlices4)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got := s.Info().Frames; got != 15 {
		t.Errorf("Frames = %d, want 15", got)
	}
	for i, au := range s.aus {
		if got := countSlices(au); got != 4 {
			t.Errorf("au[%d] has %d slices, want 4", i, got)
		}
		if wantIDR := i == 0; au.idr != wantIDR {
			t.Errorf("au[%d].idr = %v, want %v", i, au.idr, wantIDR)
		}
	}
}

func TestParseSEIStartsAccessUnit(t *testing.T) {
	// An SEI after a slice starts a new access unit, so inserting one in
	// front of every P slice must not change the frame count.
	sei := []byte{0x06, 0x05, 0x01, 0x00, 0x80} // user_data_unregistered stub
	var nalus [][]byte
	for _, n := range fixtureNALUs(t) {
		if naluType(n) == h264.NALUTypeNonIDR {
			nalus = append(nalus, sei)
		}
		nalus = append(nalus, n)
	}
	s, err := Parse(annexB(t, nalus))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if got := s.Info().Frames; got != 30 {
		t.Fatalf("Frames = %d, want 30", got)
	}
	for i, au := range s.aus {
		if got := countSlices(au); got != 1 {
			t.Errorf("au[%d] has %d slices, want 1", i, got)
		}
		if !au.idr && naluType(au.nalus[0]) != h264.NALUTypeSEI {
			t.Errorf("au[%d] does not start with the SEI", i)
		}
	}
}

func TestParseReordersPartialParameterSets(t *testing.T) {
	// The second IDR carries only an SPS; the result must be SPS, PPS, ...
	var nalus [][]byte
	seenSlice := false
	for _, n := range fixtureNALUs(t) {
		switch naluType(n) {
		case h264.NALUTypePPS:
			if seenSlice {
				continue
			}
		case h264.NALUTypeIDR, h264.NALUTypeNonIDR:
			seenSlice = true
		}
		nalus = append(nalus, n)
	}
	s, err := Parse(annexB(t, nalus))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	au := s.aus[15]
	if !au.idr {
		t.Fatal("au[15] is not IDR")
	}
	var types []h264.NALUType
	for _, n := range au.nalus {
		types = append(types, naluType(n))
	}
	if len(types) < 3 || types[0] != h264.NALUTypeSPS || types[1] != h264.NALUTypePPS {
		t.Fatalf("au[15] NALU types = %v, want SPS, PPS, ...", types)
	}
	for _, typ := range types[2:] {
		if typ == h264.NALUTypeSPS || typ == h264.NALUTypePPS {
			t.Errorf("au[15] has a duplicate parameter set: %v", types)
		}
	}
}

func TestParseDropsAUD(t *testing.T) {
	aud := []byte{0x09, 0xf0}
	var nalus [][]byte
	for _, n := range fixtureNALUs(t) {
		if naluType(n) == h264.NALUTypeSPS || naluType(n) == h264.NALUTypeNonIDR {
			nalus = append(nalus, aud)
		}
		nalus = append(nalus, n)
	}
	s, err := Parse(annexB(t, nalus))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if got := s.Info().Frames; got != 30 {
		t.Errorf("Frames = %d, want 30", got)
	}
}

func TestParseErrors(t *testing.T) {
	all := fixtureNALUs(t)
	filter := func(drop func(i int, n []byte) bool) [][]byte {
		var out [][]byte
		for i, n := range all {
			if !drop(i, n) {
				out = append(out, n)
			}
		}
		return out
	}
	firstIDR := -1
	for i, n := range all {
		if naluType(n) == h264.NALUTypeIDR {
			firstIDR = i
			break
		}
	}

	if naluType(all[0]) != h264.NALUTypeSPS || naluType(all[1]) != h264.NALUTypePPS {
		t.Fatal("fixture does not start with SPS, PPS")
	}
	changedSPS := bytes.Clone(all[0])
	changedSPS[3]++ // level_idc

	tests := []struct {
		name string
		data []byte
		want error
	}{
		{"empty", nil, ErrMalformedNALU},
		{"not annex-b", []byte("hello world"), ErrMalformedNALU},
		{"only start code", []byte{0, 0, 0, 1}, ErrNoAccessUnits},
		{"b frames", readFixture(t, fixtureBFrames), ErrBFrame},
		{
			"no sps",
			annexB(t, filter(func(_ int, n []byte) bool { return naluType(n) == h264.NALUTypeSPS })),
			ErrMissingSPS,
		},
		{
			"no pps",
			annexB(t, filter(func(_ int, n []byte) bool { return naluType(n) == h264.NALUTypePPS })),
			ErrMissingPPS,
		},
		{
			"starts with p frame",
			annexB(t, filter(func(i int, _ []byte) bool { return i == firstIDR })),
			ErrNotIDRStart,
		},
		{
			"sps changes",
			annexB(t, append(all[:len(all):len(all)], changedSPS, all[1], all[firstIDR])),
			ErrParameterChange,
		},
		{
			"trailing parameter sets",
			annexB(t, append(all[:len(all):len(all)], all[0], all[1])),
			ErrNoSliceInAccUnit,
		},
		{
			"data partitioning",
			annexB(t, append(all[:len(all):len(all)], []byte{0x02, 0x80})),
			ErrUnsupportedNALU,
		},
		{
			"truncated slice header",
			annexB(t, append(all[:len(all):len(all)], []byte{0x41})),
			ErrMalformedNALU,
		},
		{
			"forbidden zero bit",
			annexB(t, append(all[:len(all):len(all)], []byte{0xc1, 0x80})),
			ErrMalformedNALU,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse(tt.data)
			if !errors.Is(err, tt.want) {
				t.Errorf("Parse() error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestLoadErrors(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing.h264")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Load(missing) error = %v, want ErrNotExist", err)
	}
	if _, err := Load(fixtureBFrames); !errors.Is(err, ErrBFrame) {
		t.Errorf("Load(bframes) error = %v, want ErrBFrame", err)
	}
	_, err := Load(fixtureInterl)
	if !errors.Is(err, ErrInterlaced) {
		t.Errorf("Load(interlaced) error = %v, want ErrInterlaced", err)
	} else if !strings.Contains(err.Error(), "only progressive") {
		t.Errorf("Load(interlaced) error %q does not mention progressive-only support", err)
	}
}

func TestProfileName(t *testing.T) {
	for idc, want := range map[uint8]string{66: "Baseline", 77: "Main", 88: "Extended", 100: "High", 110: "High"} {
		if got := (Info{ProfileIDC: idc}).ProfileName(); got != want {
			t.Errorf("ProfileName(%d) = %q, want %q", idc, got, want)
		}
	}
}

func TestReadUE(t *testing.T) {
	// Bits: 1 | 010 | 011 | 00100 | 0001000 -> 0, 1, 2, 3, 7
	r := bitReader{buf: []byte{0b1010_0110, 0b0100_0001, 0b0000_0000}}
	for _, want := range []uint32{0, 1, 2, 3, 7} {
		got, ok := r.readUE()
		if !ok || got != want {
			t.Fatalf("readUE() = %d, %v, want %d", got, ok, want)
		}
	}
	if _, ok := r.readUE(); ok {
		t.Error("readUE() past end succeeded")
	}
}
