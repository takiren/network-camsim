// Package fault defines the faults a simulated camera can exhibit, the
// per-camera fault state (runtime injections combined with a configured
// scenario, with automatic expiry) and per-packet decision helpers.
//
// The package is pure logic: it does not touch RTSP, ONVIF or the network.
// Integration into the media and control paths lives elsewhere.
//
// All types round-trip through both github.com/goccy/go-yaml and
// encoding/json. Durations are written as Go duration strings such as "30s".
package fault

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Kind names a fault type. The value is the key used in YAML and JSON.
type Kind string

// Fault kinds (design 8.1).
const (
	KindOffline    Kind = "offline"
	KindDisconnect Kind = "disconnect"
	KindFreeze     Kind = "freeze"
	KindLoss       Kind = "loss"
	KindDelay      Kind = "delay"
	KindIDROnly    Kind = "idr_only"
	KindTSJump     Kind = "ts_jump"
	KindRTSPError  Kind = "rtsp_error"
	KindAuthFail   Kind = "auth_fail"
	KindONVIFError Kind = "onvif_error"
	KindONVIFDelay Kind = "onvif_delay"
	KindClockSkew  Kind = "clock_skew"
)

// Kinds lists every fault kind in a stable order (the field order of Set).
var Kinds = []Kind{
	KindOffline, KindDisconnect, KindFreeze, KindLoss, KindDelay, KindIDROnly,
	KindTSJump, KindRTSPError, KindAuthFail, KindONVIFError, KindONVIFDelay,
	KindClockSkew,
}

// Duration is a time.Duration that is encoded as a duration string ("30s")
// in YAML and JSON.
type Duration time.Duration

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", string(b), err)
	}
	*d = Duration(v)
	return nil
}

// Limits checked by Validate.
const (
	// MaxDelay bounds Delay.Base + Delay.Jitter. Consumers size their
	// buffers for it.
	MaxDelay = 30 * time.Second
	// maxDuration bounds every other duration, so that adding a few of them
	// to each other or to a time cannot overflow.
	maxDuration = 100 * 365 * 24 * time.Hour
	// maxBurst bounds Loss.Burst.
	maxBurst = 1_000_000
)

// checkDuration reports an error when d is out of [-maxDuration, maxDuration].
func checkDuration(name string, d Duration) error {
	if d.D() > maxDuration || d.D() < -maxDuration {
		return fmt.Errorf("%s: %v is out of range (at most %v)", name, d.D(), maxDuration)
	}
	return nil
}

// D returns d as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// OfflineMode selects how an offline camera behaves.
type OfflineMode string

// Offline modes.
const (
	// OfflineRefuse refuses connections. It is the default.
	OfflineRefuse OfflineMode = "refuse"
	// OfflineBlackhole accepts connections but never answers.
	OfflineBlackhole OfflineMode = "blackhole"
)

// Offline makes RTSP and ONVIF stop answering.
type Offline struct {
	// Mode is refuse (default when empty) or blackhole.
	Mode OfflineMode `yaml:"mode,omitempty" json:"mode,omitempty"`
}

// EffectiveMode returns Mode, defaulting to OfflineRefuse.
func (o *Offline) EffectiveMode() OfflineMode {
	if o.Mode == "" {
		return OfflineRefuse
	}
	return o.Mode
}

// Disconnect drops existing sessions once, without TEARDOWN. Reconnects are
// accepted. It is an event rather than a lasting state: see
// Snapshot.DisconnectSeq.
type Disconnect struct{}

// Freeze stops sending RTP while keeping sessions (RTCP continues).
type Freeze struct{}

// Loss drops RTP packets at random.
type Loss struct {
	// Rate is the long-run fraction of packets dropped, in [0, 1].
	Rate float64 `yaml:"rate" json:"rate"`
	// Burst is the number of consecutive packets dropped per loss event.
	// Zero means 1.
	Burst int `yaml:"burst,omitempty" json:"burst,omitempty"`
}

// Delay delays sending. Each packet is delayed by Base plus a uniform random
// offset in [-Jitter, +Jitter], never below zero. Base + Jitter must not
// exceed MaxDelay.
type Delay struct {
	Base   Duration `yaml:"base,omitempty" json:"base,omitempty"`
	Jitter Duration `yaml:"jitter,omitempty" json:"jitter,omitempty"`
}

// IDROnly sends IDR access units only.
type IDROnly struct{}

// TSJump makes RTP timestamps discontinuous: while active, timestamps are
// shifted by Offset.
type TSJump struct {
	// Offset is the shift. Zero means the integration's default.
	Offset Duration `yaml:"offset,omitempty" json:"offset,omitempty"`
}

// RTSPError answers RTSP requests with a fixed status code.
type RTSPError struct {
	// Method is the RTSP method (e.g. DESCRIBE, in any case). Empty matches
	// every method.
	Method string `yaml:"method,omitempty" json:"method,omitempty"`
	// Status is the RTSP status code to return (e.g. 503), from 300 to 599:
	// a success status without the effect of the request makes no sense.
	Status int `yaml:"status" json:"status"`
}

// Matches reports whether the fault applies to the RTSP method.
func (e *RTSPError) Matches(method string) bool {
	return e.Method == "" || strings.EqualFold(e.Method, method)
}

// rtspMethods are the methods RTSPError accepts (RFC 2326).
var rtspMethods = []string{
	"OPTIONS", "DESCRIBE", "SETUP", "PLAY", "PAUSE", "TEARDOWN", "GET_PARAMETER",
	"SET_PARAMETER", "ANNOUNCE", "RECORD",
}

// ParseRTSPError parses the CLI form "METHOD=CODE" (e.g. "DESCRIBE=503").
// A bare "CODE" applies to every method.
func ParseRTSPError(s string) (*RTSPError, error) {
	method, code, ok := strings.Cut(s, "=")
	if !ok {
		method, code = "", s
	}
	status, err := strconv.Atoi(code)
	if err != nil {
		return nil, fmt.Errorf("invalid rtsp error %q: want METHOD=CODE", s)
	}
	e := &RTSPError{Method: strings.ToUpper(method), Status: status}
	if err := e.validate(); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *RTSPError) validate() error {
	var errs []error
	if e.Status < 300 || e.Status > 599 {
		errs = append(errs, fmt.Errorf("rtsp_error: status %d out of range [300, 599]", e.Status))
	}
	if e.Method != "" && !slices.Contains(rtspMethods, strings.ToUpper(e.Method)) {
		errs = append(errs, fmt.Errorf("rtsp_error: unknown method %q (want one of %s)", e.Method, strings.Join(rtspMethods, ", ")))
	}
	return errors.Join(errs...)
}

// AuthFail returns 401 even for valid credentials (RTSP and ONVIF).
type AuthFail struct{}

// ONVIFError answers ONVIF requests with a SOAP Fault.
type ONVIFError struct {
	// Actions limits the fault to these ONVIF actions (e.g. GetProfiles).
	// Empty matches every action. Names are not checked: a fault may also
	// apply to actions the simulator does not implement.
	Actions []string `yaml:"actions,omitempty" json:"actions,omitempty"`
	// Reason is the optional fault reason text.
	Reason string `yaml:"reason,omitempty" json:"reason,omitempty"`
}

// Matches reports whether the fault applies to the ONVIF action.
func (e *ONVIFError) Matches(action string) bool { return matchAction(e.Actions, action) }

// ONVIFDelay delays ONVIF responses.
type ONVIFDelay struct {
	// Actions limits the fault to these ONVIF actions. Empty matches every
	// action. Names are not checked, see ONVIFError.
	Actions []string `yaml:"actions,omitempty" json:"actions,omitempty"`
	Delay   Duration `yaml:"delay" json:"delay"`
}

// Matches reports whether the fault applies to the ONVIF action.
func (e *ONVIFDelay) Matches(action string) bool { return matchAction(e.Actions, action) }

func matchAction(actions []string, action string) bool {
	if len(actions) == 0 {
		return true
	}
	for _, a := range actions {
		if strings.EqualFold(a, action) {
			return true
		}
	}
	return false
}

// ClockSkew shifts the time reported by GetSystemDateAndTime.
type ClockSkew struct {
	Offset Duration `yaml:"offset" json:"offset"`
}

// Set is a set of faults, at most one per kind. A nil field means the fault
// is not present. Set values are comparable with ==; the pointed-to values
// must be treated as immutable once handed to a State.
//
// When decoded as part of a Step or Injection, a fault written as null is
// accepted as {} for kinds without required parameters (offline,
// disconnect, freeze, idr_only, auth_fail, ts_jump) and rejected for the
// others; see null.go for the rationale.
type Set struct {
	Offline    *Offline    `yaml:"offline,omitempty" json:"offline,omitempty"`
	Disconnect *Disconnect `yaml:"disconnect,omitempty" json:"disconnect,omitempty"`
	Freeze     *Freeze     `yaml:"freeze,omitempty" json:"freeze,omitempty"`
	Loss       *Loss       `yaml:"loss,omitempty" json:"loss,omitempty"`
	Delay      *Delay      `yaml:"delay,omitempty" json:"delay,omitempty"`
	IDROnly    *IDROnly    `yaml:"idr_only,omitempty" json:"idr_only,omitempty"`
	TSJump     *TSJump     `yaml:"ts_jump,omitempty" json:"ts_jump,omitempty"`
	RTSPError  *RTSPError  `yaml:"rtsp_error,omitempty" json:"rtsp_error,omitempty"`
	AuthFail   *AuthFail   `yaml:"auth_fail,omitempty" json:"auth_fail,omitempty"`
	ONVIFError *ONVIFError `yaml:"onvif_error,omitempty" json:"onvif_error,omitempty"`
	ONVIFDelay *ONVIFDelay `yaml:"onvif_delay,omitempty" json:"onvif_delay,omitempty"`
	ClockSkew  *ClockSkew  `yaml:"clock_skew,omitempty" json:"clock_skew,omitempty"`
}

// Has reports whether the fault of kind k is present.
func (s Set) Has(k Kind) bool {
	switch k {
	case KindOffline:
		return s.Offline != nil
	case KindDisconnect:
		return s.Disconnect != nil
	case KindFreeze:
		return s.Freeze != nil
	case KindLoss:
		return s.Loss != nil
	case KindDelay:
		return s.Delay != nil
	case KindIDROnly:
		return s.IDROnly != nil
	case KindTSJump:
		return s.TSJump != nil
	case KindRTSPError:
		return s.RTSPError != nil
	case KindAuthFail:
		return s.AuthFail != nil
	case KindONVIFError:
		return s.ONVIFError != nil
	case KindONVIFDelay:
		return s.ONVIFDelay != nil
	case KindClockSkew:
		return s.ClockSkew != nil
	}
	return false
}

// Kinds returns the kinds present in s, in the order of Kinds.
func (s Set) Kinds() []Kind {
	var out []Kind
	for _, k := range Kinds {
		if s.Has(k) {
			out = append(out, k)
		}
	}
	return out
}

// IsEmpty reports whether no fault is present.
func (s Set) IsEmpty() bool { return s == Set{} }

// Only returns a Set holding just the fault of kind k from s.
func (s Set) Only(k Kind) Set {
	var o Set
	o.copyKind(k, s)
	return o
}

func (s *Set) copyKind(k Kind, src Set) {
	switch k {
	case KindOffline:
		s.Offline = src.Offline
	case KindDisconnect:
		s.Disconnect = src.Disconnect
	case KindFreeze:
		s.Freeze = src.Freeze
	case KindLoss:
		s.Loss = src.Loss
	case KindDelay:
		s.Delay = src.Delay
	case KindIDROnly:
		s.IDROnly = src.IDROnly
	case KindTSJump:
		s.TSJump = src.TSJump
	case KindRTSPError:
		s.RTSPError = src.RTSPError
	case KindAuthFail:
		s.AuthFail = src.AuthFail
	case KindONVIFError:
		s.ONVIFError = src.ONVIFError
	case KindONVIFDelay:
		s.ONVIFDelay = src.ONVIFDelay
	case KindClockSkew:
		s.ClockSkew = src.ClockSkew
	}
}

// Validate checks the parameters of every fault in s.
func (s Set) Validate() error {
	var errs []error
	if o := s.Offline; o != nil {
		switch o.Mode {
		case "", OfflineRefuse, OfflineBlackhole:
		default:
			errs = append(errs, fmt.Errorf("offline: unknown mode %q (want refuse or blackhole)", o.Mode))
		}
	}
	if l := s.Loss; l != nil {
		if l.Rate < 0 || l.Rate > 1 || math.IsNaN(l.Rate) {
			errs = append(errs, fmt.Errorf("loss: rate %v out of range [0, 1]", l.Rate))
		}
		if l.Burst < 0 || l.Burst > maxBurst {
			errs = append(errs, fmt.Errorf("loss: burst %d out of range [0, %d]", l.Burst, maxBurst))
		}
	}
	if d := s.Delay; d != nil {
		if d.Base < 0 || d.Jitter < 0 {
			errs = append(errs, errors.New("delay: base and jitter must not be negative"))
		} else if d.Base.D() > MaxDelay || d.Jitter.D() > MaxDelay-d.Base.D() {
			errs = append(errs, fmt.Errorf("delay: base + jitter must not exceed %v", MaxDelay))
		}
	}
	if j := s.TSJump; j != nil {
		if err := checkDuration("ts_jump: offset", j.Offset); err != nil {
			errs = append(errs, err)
		}
	}
	if c := s.ClockSkew; c != nil {
		if err := checkDuration("clock_skew: offset", c.Offset); err != nil {
			errs = append(errs, err)
		}
	}
	if e := s.RTSPError; e != nil {
		if err := e.validate(); err != nil {
			errs = append(errs, err)
		}
	}
	if d := s.ONVIFDelay; d != nil {
		if d.Delay < 0 {
			errs = append(errs, errors.New("onvif_delay: delay must not be negative"))
		} else if err := checkDuration("onvif_delay: delay", d.Delay); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
