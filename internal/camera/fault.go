package camera

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/pion/rtp"

	"github.com/takiren/network-camsim/internal/fault"
	"github.com/takiren/network-camsim/internal/media"
	"github.com/takiren/network-camsim/internal/onvif"
	"github.com/takiren/network-camsim/internal/rtsp"
)

// This file connects the fault state of a camera (internal/fault) to its
// services (design 8.2):
//
//   - media path: faultHook, one per RTSP session;
//   - RTSP control path: Camera.InterceptRTSP;
//   - ONVIF: Camera.onvifHooks;
//   - everything served over HTTP, snapshot included: Camera.offlineHTTP;
//   - sessions dropped by disconnect and offline: Camera.watchFaults.

// defaultTSJump is the timestamp shift of a ts_jump without offset.
const defaultTSJump = 10 * time.Second

// maxDelay is the delay fault that a session can hold back without losing
// access units: the subscriptions of the media source are sized for it.
const maxDelay = 30 * time.Second

// systemClock is the default fault.Clock of the cameras.
type systemClock struct{}

func (systemClock) Now() time.Time                         { return time.Now() }
func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// InjectFault adds runtime faults to the camera (see fault.State.Inject).
func (c *Camera) InjectFault(in fault.Injection) error { return c.faults.Inject(in) }

// ClearFaults removes the runtime faults of the camera. The scenario of the
// configuration keeps running.
func (c *Camera) ClearFaults() { c.faults.Clear() }

// startFaults starts the goroutine that keeps the fault state up to date.
// stopFaults ends it, together with everything else that waits on c.ctx.
func (c *Camera) startFaults() {
	c.wg.Go(func() { c.faults.Run(c.ctx) })
}

// stopFaults stops the fault goroutines and releases the requests held by
// a blackhole. It must be called before the camera is detached.
func (c *Camera) stopFaults() {
	c.cancel()
	c.wg.Wait()
}

// watchFaults drops the sessions of the camera when a disconnect fires and
// when it starts refusing connections, until c.ctx is done.
func (c *Camera) watchFaults(att Attachment) {
	var (
		seq     uint64
		refused bool
	)
	for {
		// Get the channel first, so that no change is missed.
		changed := c.faults.Changed()
		p := c.faults.Snapshot()
		refuse := offlineMode(p) == fault.OfflineRefuse
		if p.DisconnectSeq > seq || (refuse && !refused) {
			att.DropSessions()
		}
		seq, refused = p.DisconnectSeq, refuse
		select {
		case <-c.ctx.Done():
			return
		case <-changed:
		}
	}
}

// offlineMode returns the mode of the offline fault in p, "" when the
// camera is not offline.
func offlineMode(p *fault.Snapshot) fault.OfflineMode {
	if p.Faults.Offline == nil {
		return ""
	}
	return p.Faults.Offline.EffectiveMode()
}

// admit applies the offline fault to one request. It reports whether the
// request may be handled; if not, the connection must be closed without an
// answer. A blackhole blocks until the fault ends (the request is then
// handled, like one that TCP retransmitted), ctx is done or the camera is
// removed.
func (c *Camera) admit(ctx context.Context) bool {
	for {
		changed := c.faults.Changed()
		switch offlineMode(c.faults.Snapshot()) {
		case "":
			return true
		case fault.OfflineRefuse:
			return false
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		case <-c.ctx.Done():
			return false
		}
	}
}

// InterceptRTSP applies the control path faults to an RTSP request, in the
// order offline, rtsp_error, auth_fail. Strategies pass it to [rtsp.Mount].
func (c *Camera) InterceptRTSP(ctx context.Context, method string) rtsp.RequestAction {
	if !c.admit(ctx) {
		return rtsp.RequestAction{Drop: true}
	}
	f := c.faults.Snapshot().Faults
	if f.RTSPError != nil && f.RTSPError.Matches(method) {
		return rtsp.RequestAction{Status: f.RTSPError.Status}
	}
	return rtsp.RequestAction{FailAuth: f.AuthFail != nil}
}

// onvifHooks returns the ONVIF injection points of the camera.
func (c *Camera) onvifHooks() onvif.Hooks {
	return onvif.Hooks{
		Intercept: func(_ context.Context, a onvif.Action) onvif.Injection {
			f := c.faults.Snapshot().Faults
			inj := onvif.Injection{FailAuth: f.AuthFail != nil}
			if f.ONVIFDelay != nil && f.ONVIFDelay.Matches(a.Name) {
				inj.Delay = f.ONVIFDelay.Delay.D()
			}
			if f.ONVIFError != nil && f.ONVIFError.Matches(a.Name) {
				inj.Fault = onvif.ErrActionFailed(f.ONVIFError.Reason)
			}
			return inj
		},
		ClockOffset: func() time.Duration {
			if s := c.faults.Snapshot().Faults.ClockSkew; s != nil {
				return s.Offset.D()
			}
			return 0
		},
		ProtectFailAuth: func() bool { return c.faults.Snapshot().Faults.AuthFail != nil },
	}
}

// offlineHTTP applies the offline fault to every request to next. Requests
// that are not answered have their connection closed.
func (c *Camera) offlineHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The request also ends when the camera is removed: in path mode
		// the HTTP server outlives the camera.
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(c.ctx, cancel)()

		if offlineMode(c.faults.Snapshot()) == fault.OfflineBlackhole {
			// net/http notices a client that goes away only once the body
			// has been read. The rest of a larger body is left unread.
			head, err := io.ReadAll(io.LimitReader(r.Body, maxHeldBody))
			if err != nil {
				panic(http.ErrAbortHandler)
			}
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(head), r.Body), r.Body}
		}
		if !c.admit(ctx) {
			panic(http.ErrAbortHandler) // closes the connection
		}
		rw := &recordingWriter{ResponseWriter: w}
		next.ServeHTTP(rw, r.WithContext(ctx))
		if !rw.wrote && ctx.Err() != nil {
			// The handler gave up (onvif_delay); do not send an empty 200.
			panic(http.ErrAbortHandler)
		}
	})
}

// recordingWriter records whether a response was started.
type recordingWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *recordingWriter) WriteHeader(code int) {
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *recordingWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

// Unwrap supports http.ResponseController.
func (w *recordingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// maxHeldBody is how much of a request body is read while the camera is a
// blackhole. It exceeds what the ONVIF handler accepts.
const maxHeldBody = 2 << 20

// NewSessionHook returns the hook that applies the media path faults to a
// new RTSP session of the camera. Strategies pass it to [rtsp.Mount].
func (c *Camera) NewSessionHook(rtsp.SessionInfo) rtsp.SessionHook {
	return newFaultHook(c.faults, c.clock, rand.Uint64())
}

// faultHook applies the media path faults to one session: freeze, idr_only
// and ts_jump (and offline, whose sessions go silent) to access units, then
// loss and delay to packets. All sessions of a camera share its fault state,
// so the access unit faults affect them alike; loss and jitter are drawn per
// session.
type faultHook struct {
	faults  *fault.State
	clock   fault.Clock
	decider *fault.PacketDecider

	// needIDR is set after access units were withheld: the next ones refer
	// to pictures the client has not seen, until an IDR arrives.
	needIDR bool

	// The delay is counted from when the source emitted an access unit, not
	// from when this session gets to it: a delayed session is always behind.
	// origin is the estimated time at which the source was at PTS 0.
	ctx    context.Context // the sender origin belongs to (one per PLAY)
	origin time.Time
	// emitted is when the source emitted the current access unit.
	emitted time.Time
	// lastDue is the due time of the previous access unit; jitter does not
	// reorder access units.
	lastDue time.Time
}

func newFaultHook(s *fault.State, clock fault.Clock, seed uint64) *faultHook {
	return &faultHook{faults: s, clock: clock, decider: fault.NewPacketDecider(seed)}
}

// AccessUnit implements rtsp.SessionHook.
func (h *faultHook) AccessUnit(ctx context.Context, au *media.AccessUnit) bool {
	f := h.faults.Snapshot().Faults
	h.trackSource(ctx, au.PTS, f.Delay != nil)

	if f.Offline != nil || f.Freeze != nil || (f.IDROnly != nil && !au.IDR) {
		h.needIDR = true
		return false
	}
	if h.needIDR && !au.IDR {
		return false
	}
	h.needIDR = false
	if f.TSJump != nil {
		d := f.TSJump.Offset.D()
		if d == 0 {
			d = defaultTSJump
		}
		au.PTS += durationToPTS(d)
	}
	return true
}

// trackSource updates origin and emitted for the access unit at pts.
func (h *faultHook) trackSource(ctx context.Context, pts int64, delayed bool) {
	now := h.clock.Now()
	origin := now.Add(-ptsToDuration(pts))
	// While delayed, access units are picked up late, so only an earlier
	// origin is a better estimate. Otherwise follow the source, whose clock
	// may have stalled (e.g. the host was suspended).
	if !delayed || ctx != h.ctx || origin.Before(h.origin) {
		h.origin = origin
	}
	if ctx != h.ctx {
		h.ctx, h.lastDue = ctx, time.Time{}
	}
	h.emitted = h.origin.Add(ptsToDuration(pts))
}

// Packets implements rtsp.SessionHook.
func (h *faultHook) Packets(ctx context.Context, pkts []*rtp.Packet) []*rtp.Packet {
	f := h.faults.Snapshot().Faults
	kept := pkts[:0]
	for _, p := range pkts {
		if !h.decider.Drop(f.Loss) {
			kept = append(kept, p)
		}
	}
	h.delay(ctx, f.Delay)
	return kept
}

// delay waits until the current access unit is due under dl, the delay
// fault changes or ctx is done.
func (h *faultHook) delay(ctx context.Context, dl *fault.Delay) {
	if dl == nil {
		h.lastDue = time.Time{}
		return
	}
	due := h.emitted.Add(h.decider.Delay(dl))
	if due.Before(h.lastDue) {
		due = h.lastDue
	}
	h.lastDue = due
	wait := due.Sub(h.clock.Now())
	if wait <= 0 {
		return
	}
	timer := h.clock.After(wait)
	for {
		changed := h.faults.Changed()
		if h.faults.Snapshot().Faults.Delay != dl {
			h.lastDue = time.Time{}
			return
		}
		select {
		case <-timer:
			return
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

// ptsToDuration converts 90 kHz ticks to a duration.
func ptsToDuration(pts int64) time.Duration {
	return time.Duration(pts/media.ClockRate)*time.Second +
		time.Duration(pts%media.ClockRate)*time.Second/media.ClockRate
}

// durationToPTS converts a duration to 90 kHz ticks.
func durationToPTS(d time.Duration) int64 {
	return int64(d/time.Second)*media.ClockRate +
		int64(d%time.Second)*media.ClockRate/int64(time.Second)
}
