// Package media loads H.264 elementary streams into memory and plays them
// out in a loop, fanning the access units out to any number of subscribers.
//
// A [Stream] is the parsed, validated content of an Annex-B file. A [Source]
// plays a Stream at a fixed frame rate with a single clock and delivers each
// [AccessUnit] to every [Subscription].
package media

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
)

// ClockRate is the RTP clock rate of H.264 video. [AccessUnit.PTS] is
// expressed in units of 1/ClockRate seconds.
const ClockRate = 90000

// Validation errors returned by [Parse] and [Load]. They are wrapped, so use
// [errors.Is] to test for them.
var (
	ErrNoAccessUnits    = errors.New("no access units found")
	ErrNotIDRStart      = errors.New("stream does not start with an IDR access unit")
	ErrMissingSPS       = errors.New("first access unit has no SPS")
	ErrMissingPPS       = errors.New("first access unit has no PPS")
	ErrBFrame           = errors.New("stream contains B slices")
	ErrParameterChange  = errors.New("SPS/PPS changes within the stream")
	ErrUnsupportedNALU  = errors.New("unsupported NAL unit")
	ErrMalformedNALU    = errors.New("malformed NAL unit")
	ErrNoSliceInAccUnit = errors.New("access unit without slice data")
	ErrInterlaced       = errors.New("interlaced stream (frame_mbs_only_flag=0); only progressive H.264 is supported")
)

// Codec identifies the video encoding of a media source.
type Codec string

const (
	// CodecH264 is an H.264 elementary stream (RFC 6184).
	CodecH264 Codec = "H264"
	// CodecMJPEG is Motion JPEG (RFC 2435).
	CodecMJPEG Codec = "JPEG"
)

// AccessUnit is one coded picture.
//
// For CodecH264, NALUs holds the NAL units without start codes, in decoding
// order, which is the form gortsplib's H.264 RTP encoder accepts. For
// CodecMJPEG, JPEG holds an RFC 2435-compatible JPEG frame. Both slices and
// their bytes are shared between all subscribers and loop iterations and must
// not be modified; copy before appending or editing.
type AccessUnit struct {
	// NALUs are the NAL units of an H.264 picture. IDR access units always
	// carry SPS and PPS in front of the slice data.
	NALUs [][]byte
	// JPEG is the RFC 2435-compatible JPEG bytes of an MJPEG frame.
	JPEG []byte
	// PTS is the presentation timestamp in 90 kHz ticks ([ClockRate]). It
	// keeps increasing monotonically across loop iterations. Because the
	// stream has no B frames, PTS equals DTS.
	PTS int64
	// IDR reports whether the access unit is an IDR picture, i.e. a point at
	// which a decoder can start. Always true for MJPEG.
	IDR bool
	// Emitted is when the [Source] sent the access unit to its subscribers.
	Emitted time.Time
}

// Stream is a parsed and validated H.264 elementary stream held in memory.
// It is immutable and safe for concurrent use.
type Stream struct {
	sps, pps []byte
	info     Info
	aus      []accessUnit
}

// accessUnit is an access unit of a Stream before it gets a timestamp.
type accessUnit struct {
	nalus [][]byte
	idr   bool
}

// Info describes the video in a Stream or ImageDir.
type Info struct {
	// Codec is CodecH264 or CodecMJPEG.
	Codec Codec
	// Width and Height are the picture size in pixels.
	Width, Height int
	// ProfileIDC, Constraints and LevelIDC are bytes 1..3 of the SPS
	// (profile_idc, constraint_set flags, level_idc) for H.264 streams.
	ProfileIDC, Constraints, LevelIDC uint8
	// GOPSize is the largest distance, in frames, between two consecutive
	// IDR pictures, including the distance across the loop boundary.
	GOPSize int
	// Frames is the number of access units (or images) in one loop iteration.
	Frames int
}

// ProfileLevelID returns the SDP profile-level-id parameter (RFC 6184), e.g.
// "4d400a".
func (i Info) ProfileLevelID() string {
	return fmt.Sprintf("%02x%02x%02x", i.ProfileIDC, i.Constraints, i.LevelIDC)
}

// ProfileName returns the name of the H.264 profile as used by ONVIF
// (tt:H264Profile): "Baseline", "Main", "Extended" or "High". Profiles that
// ONVIF cannot express (High 10 and above) are reported as "High".
func (i Info) ProfileName() string {
	switch i.ProfileIDC {
	case 66:
		return "Baseline"
	case 77:
		return "Main"
	case 88:
		return "Extended"
	default:
		return "High"
	}
}

// Load reads and parses the Annex-B H.264 file at path. See [Parse].
func Load(path string) (*Stream, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("media: %w", err)
	}
	s, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("media: %s: %w", path, err)
	}
	return s, nil
}

// Parse splits an Annex-B H.264 elementary stream into access units and
// validates it. The stream must be progressive (frame_mbs_only_flag=1), must
// start with an IDR access unit that carries SPS and PPS, must not contain B
// slices, and must use a single SPS and PPS throughout. Access unit delimiters, end-of-sequence/stream and filler NAL
// units are dropped.
//
// The returned Stream references data, which must not be modified afterwards.
func Parse(data []byte) (*Stream, error) {
	nalus, err := splitAnnexB(data)
	if err != nil {
		return nil, err
	}

	var (
		s       Stream
		aus     []accessUnit
		cur     accessUnit
		curVCL  bool
		hasSPS  bool
		hasPPS  bool
		flushAU = func() {
			if len(cur.nalus) > 0 {
				aus = append(aus, cur)
			}
			cur = accessUnit{}
			curVCL = false
		}
	)

	for _, nalu := range nalus {
		typ := h264.NALUType(nalu[0] & 0x1f)
		switch typ {
		case h264.NALUTypeAccessUnitDelimiter, h264.NALUTypeEndOfSequence,
			h264.NALUTypeEndOfStream, h264.NALUTypeFillerData:
			if typ == h264.NALUTypeAccessUnitDelimiter && curVCL {
				flushAU()
			}
			continue

		case h264.NALUTypeNonIDR, h264.NALUTypeIDR:
			firstMB, sliceType, err := parseSliceHeader(nalu)
			if err != nil {
				return nil, err
			}
			if sliceType%5 == 1 {
				return nil, ErrBFrame
			}
			if curVCL && firstMB == 0 {
				flushAU()
			}
			curVCL = true
			if typ == h264.NALUTypeIDR {
				cur.idr = true
			}

		case h264.NALUTypeDataPartitionA, h264.NALUTypeDataPartitionB,
			h264.NALUTypeDataPartitionC:
			return nil, fmt.Errorf("%w: %v", ErrUnsupportedNALU, typ)

		case h264.NALUTypeSPS:
			if curVCL {
				flushAU()
			}
			if s.sps == nil {
				s.sps = nalu
			} else if !bytes.Equal(s.sps, nalu) {
				return nil, ErrParameterChange
			}
			if len(aus) == 0 {
				hasSPS = true
			}

		case h264.NALUTypePPS:
			if curVCL {
				flushAU()
			}
			if s.pps == nil {
				s.pps = nalu
			} else if !bytes.Equal(s.pps, nalu) {
				return nil, ErrParameterChange
			}
			if len(aus) == 0 {
				hasPPS = true
			}

		default:
			// SEI, prefix and reserved types 14..18 start a new access unit
			// (H.264 7.4.1.2.3). Other types stay with the current one.
			if curVCL && (typ == h264.NALUTypeSEI ||
				(typ >= h264.NALUTypePrefix && typ <= h264.NALUTypeReserved18)) {
				flushAU()
			}
		}
		cur.nalus = append(cur.nalus, nalu)
	}
	if len(cur.nalus) > 0 && !curVCL {
		return nil, ErrNoSliceInAccUnit
	}
	flushAU()

	if len(aus) == 0 {
		return nil, ErrNoAccessUnits
	}
	if !aus[0].idr {
		return nil, ErrNotIDRStart
	}
	if !hasSPS {
		return nil, ErrMissingSPS
	}
	if !hasPPS {
		return nil, ErrMissingPPS
	}

	var sps h264.SPS
	if err := sps.Unmarshal(s.sps); err != nil {
		return nil, fmt.Errorf("%w: SPS: %w", ErrMalformedNALU, err)
	}
	if len(s.sps) < 4 {
		return nil, fmt.Errorf("%w: SPS too short", ErrMalformedNALU)
	}
	if !sps.FrameMbsOnlyFlag {
		// Field pictures (PAFF) would be counted as frames and play at the
		// wrong speed. MBAFF is rejected too, to keep the check simple.
		return nil, ErrInterlaced
	}

	gop, lastIDR := 0, 0
	for i := range aus {
		if !aus[i].idr {
			continue
		}
		gop = max(gop, i-lastIDR)
		lastIDR = i
		aus[i].nalus = withParameterSets(aus[i].nalus, s.sps, s.pps)
	}
	gop = max(gop, len(aus)-lastIDR)
	for i := range aus {
		// Leave no spare capacity, so an append by a consumer reallocates
		// instead of writing into the shared backing array.
		aus[i].nalus = aus[i].nalus[:len(aus[i].nalus):len(aus[i].nalus)]
	}

	s.aus = aus
	s.info = Info{
		Codec:       CodecH264,
		Width:       sps.Width(),
		Height:      sps.Height(),
		ProfileIDC:  s.sps[1],
		Constraints: s.sps[2],
		LevelIDC:    s.sps[3],
		GOPSize:     gop,
		Frames:      len(aus),
	}
	return &s, nil
}

// SPS returns the sequence parameter set NAL unit (without start code). The
// returned slice must not be modified.
func (s *Stream) SPS() []byte { return s.sps }

// PPS returns the picture parameter set NAL unit (without start code). The
// returned slice must not be modified.
func (s *Stream) PPS() []byte { return s.pps }

// Info returns a description of the video.
func (s *Stream) Info() Info { return s.info }

// withParameterSets returns nalus unchanged if it carries both SPS and PPS.
// Otherwise it returns a new slice ordered [SPS, PPS, other NAL units...],
// dropping any in-band parameter set so the order is always SPS before PPS.
func withParameterSets(nalus [][]byte, sps, pps []byte) [][]byte {
	var hasSPS, hasPPS bool
	for _, n := range nalus {
		switch h264.NALUType(n[0] & 0x1f) {
		case h264.NALUTypeSPS:
			hasSPS = true
		case h264.NALUTypePPS:
			hasPPS = true
		}
	}
	if hasSPS && hasPPS {
		return nalus
	}
	out := make([][]byte, 0, len(nalus)+2)
	out = append(out, sps, pps)
	for _, n := range nalus {
		switch h264.NALUType(n[0] & 0x1f) {
		case h264.NALUTypeSPS, h264.NALUTypePPS:
		default:
			out = append(out, n)
		}
	}
	return out
}

// splitAnnexB splits an Annex-B byte stream into NAL units without start
// codes. Unlike h264.AnnexB.Unmarshal it has no limit on the number of NAL
// units, so it works on whole files.
func splitAnnexB(data []byte) ([][]byte, error) {
	startCode := []byte{0, 0, 1}
	i := bytes.Index(data, startCode)
	if i < 0 || !isZeros(data[:i]) {
		return nil, fmt.Errorf("%w: not an Annex-B stream", ErrMalformedNALU)
	}
	pos := i + 3

	var nalus [][]byte
	for pos < len(data) {
		end := len(data)
		next := len(data)
		if j := bytes.Index(data[pos:], startCode); j >= 0 {
			end = pos + j
			next = end + 3
		}
		// Strip trailing_zero_8bits and the leading zero of a 4-byte start
		// code. A NAL unit never ends with a zero byte.
		nalu := bytes.TrimRight(data[pos:end], "\x00")
		if len(nalu) > 0 {
			if nalu[0]&0x80 != 0 {
				return nil, fmt.Errorf("%w: forbidden_zero_bit set", ErrMalformedNALU)
			}
			nalus = append(nalus, nalu)
		}
		pos = next
	}
	return nalus, nil
}

func isZeros(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// parseSliceHeader returns first_mb_in_slice and slice_type of a slice NAL
// unit.
func parseSliceHeader(nalu []byte) (firstMB, sliceType uint32, err error) {
	// Two Exp-Golomb values fit in a few bytes; avoid unescaping the whole
	// slice.
	hdr := nalu[1:min(len(nalu), 16)]
	r := bitReader{buf: h264.EmulationPreventionRemove(hdr)}
	firstMB, ok1 := r.readUE()
	sliceType, ok2 := r.readUE()
	if !ok1 || !ok2 || sliceType > 9 {
		return 0, 0, fmt.Errorf("%w: bad slice header", ErrMalformedNALU)
	}
	return firstMB, sliceType, nil
}

// bitReader reads Exp-Golomb codes from an RBSP.
type bitReader struct {
	buf []byte
	pos int // in bits
}

func (r *bitReader) readBit() (uint32, bool) {
	if r.pos >= len(r.buf)*8 {
		return 0, false
	}
	b := uint32(r.buf[r.pos/8]>>(7-r.pos%8)) & 1
	r.pos++
	return b, true
}

func (r *bitReader) readUE() (uint32, bool) {
	zeros := 0
	for {
		b, ok := r.readBit()
		if !ok {
			return 0, false
		}
		if b == 1 {
			break
		}
		zeros++
		if zeros > 31 {
			return 0, false
		}
	}
	var v uint32
	for range zeros {
		b, ok := r.readBit()
		if !ok {
			return 0, false
		}
		v = v<<1 | b
	}
	return (1<<zeros - 1) + v, true
}
