package fault

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Clock is the time source of a State. Tests inject a fake one.
type Clock interface {
	Now() time.Time
	// After returns a channel that receives once d has elapsed.
	After(d time.Duration) <-chan time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time                         { return time.Now() }
func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Source tells where an active fault comes from.
type Source string

// Fault sources.
const (
	SourceRuntime  Source = "runtime"
	SourceScenario Source = "scenario"
)

// Active describes one fault that is in effect.
type Active struct {
	Kind   Kind   `json:"kind"`
	Source Source `json:"source"`
	// Fault holds just this fault (Fault.Only(Kind) == Fault).
	Fault Set `json:"fault"`
	// Until is when the fault ends; zero means it has no scheduled end.
	Until time.Time `json:"until,omitzero"`
	// Remaining is Until minus the query time; zero when Until is zero.
	Remaining Duration `json:"remaining,omitzero"`
}

// Snapshot is an immutable view of the faults in effect for a camera. It is
// shared between readers and must not be modified.
type Snapshot struct {
	// Faults is the effective set: scenario faults overlaid with runtime
	// faults (runtime wins per kind). Faults.Disconnect is always nil; see
	// DisconnectSeq.
	Faults Set
	// DisconnectSeq counts the disconnect events that have fired so far. It
	// never decreases.
	// A consumer remembers the last value it acted on and drops its
	// sessions whenever the value grows.
	DisconnectSeq uint64

	active     []Active  // sorted by Kinds order, Remaining unset
	validUntil time.Time // next scheduled change; zero = none
}

type runtimeEntry struct {
	set   Set
	until time.Time
}

// State is the fault state of one camera: runtime injections combined with a
// scenario. Faults with a duration expire automatically. All methods are
// safe for concurrent use.
//
// Snapshot is designed for hot paths (per RTP packet): it is an atomic load
// plus, only while a timed change is pending, one clock read.
type State struct {
	clock Clock
	snap  atomic.Pointer[Snapshot]

	mu                 sync.Mutex
	runtime            map[Kind]runtimeEntry
	runtimeDisconnects uint64
	// pastDisconnects counts disconnects fired by replaced scenarios, so
	// that DisconnectSeq never decreases across SetScenario.
	pastDisconnects uint64
	scenario        Scenario
	scenarioStart   time.Time
	changed         chan struct{}
	wake            chan struct{}
}

// NewState returns an empty State. A nil clock means the system clock.
func NewState(clock Clock) *State {
	if clock == nil {
		clock = systemClock{}
	}
	s := &State{
		clock:   clock,
		runtime: make(map[Kind]runtimeEntry),
		changed: make(chan struct{}),
		wake:    make(chan struct{}, 1),
	}
	s.snap.Store(&Snapshot{})
	return s
}

// Snapshot returns the faults in effect now. The result must not be
// modified.
func (s *State) Snapshot() *Snapshot {
	p := s.snap.Load()
	if p.validUntil.IsZero() || s.clock.Now().Before(p.validUntil) {
		return p
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Another goroutine may have refreshed while we waited for the lock.
	if p := s.snap.Load(); p.validUntil.IsZero() || s.clock.Now().Before(p.validUntil) {
		return p
	}
	return s.refreshLocked()
}

// Active returns the faults in effect now with their remaining time, in the
// order of Kinds. It is meant for status output, not for hot paths.
func (s *State) Active() []Active {
	p := s.Snapshot()
	now := s.clock.Now()
	out := slices.Clone(p.active)
	for i := range out {
		if !out[i].Until.IsZero() {
			out[i].Remaining = Duration(max(out[i].Until.Sub(now), 0))
		}
	}
	return out
}

// Inject adds runtime faults. Each fault replaces a runtime fault of the
// same kind; other runtime faults are kept. in.For (if non-zero) starts now.
// A disconnect fires immediately.
func (s *State) Inject(in Injection) error {
	if err := in.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var until time.Time
	if in.For > 0 {
		until = s.clock.Now().Add(in.For.D())
	}
	for _, k := range in.Kinds() {
		if k == KindDisconnect {
			s.runtimeDisconnects++
			continue
		}
		s.runtime[k] = runtimeEntry{set: in.Only(k), until: until}
	}
	s.refreshLocked()
	s.wakeLocked()
	return nil
}

// Clear removes all runtime faults. The scenario keeps running; use
// SetScenario with an empty Scenario to stop it.
func (s *State) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.runtime)
	s.refreshLocked()
	s.wakeLocked()
}

// SetScenario replaces the scenario and starts it now ("after" is measured
// from this call). An empty scenario stops the current one.
func (s *State) SetScenario(sc Scenario) error {
	if err := sc.Validate(); err != nil {
		return err
	}
	sc.Steps = slices.Clone(sc.Steps)
	s.mu.Lock()
	defer s.mu.Unlock()
	// Fold the disconnects fired so far by the old scenario into the base.
	s.pastDisconnects = s.refreshLocked().DisconnectSeq - s.runtimeDisconnects
	s.scenario = sc
	s.scenarioStart = s.clock.Now()
	s.refreshLocked()
	s.wakeLocked()
	return nil
}

// Scenario returns the current scenario and when it started.
func (s *State) Scenario() (Scenario, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.scenario
	sc.Steps = slices.Clone(sc.Steps)
	return sc, s.scenarioStart
}

// Changed returns a channel that is closed the next time the effective
// faults or DisconnectSeq change. Time-driven changes are detected when
// Snapshot, Active or Run observes them; run Run to be notified promptly.
func (s *State) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

// Run keeps the snapshot up to date by waking at every scheduled change, so
// that Changed fires on time even when nobody calls Snapshot. It returns
// when ctx is done.
//
// Run at most one Run per State at a time (typically one goroutine per
// camera): state changes wake a single waiting Run only.
func (s *State) Run(ctx context.Context) {
	for {
		p := s.Snapshot()
		var timer <-chan time.Time
		if !p.validUntil.IsZero() {
			timer = s.clock.After(max(p.validUntil.Sub(s.clock.Now()), 0))
		}
		select {
		case <-ctx.Done():
			return
		case <-timer:
		case <-s.wake:
		}
	}
}

func (s *State) wakeLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// refreshLocked recomputes the snapshot for the current time, publishes it
// and returns it. s.mu must be held.
func (s *State) refreshLocked() *Snapshot {
	now := s.clock.Now()
	var (
		eff     Set
		sources = make(map[Kind]Active)
		next    time.Time
		seq     = s.runtimeDisconnects + s.pastDisconnects
	)
	earliest := func(t time.Time) {
		if !t.IsZero() && t.After(now) && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}

	if sc := &s.scenario; !sc.IsEmpty() {
		elapsed := max(now.Sub(s.scenarioStart), 0)
		offset, base := elapsed, s.scenarioStart
		var cycles uint64
		c := sc.cycle()
		if sc.Loop && c > 0 {
			cycles = uint64(elapsed / c)
			offset = elapsed % c
			base = s.scenarioStart.Add(time.Duration(cycles) * c)
			earliest(base.Add(c))
		}
		var discPerCycle uint64
		for i := range sc.Steps {
			st := &sc.Steps[i]
			if st.Disconnect != nil {
				if sc.Loop {
					discPerCycle++
				}
				if st.start() <= offset {
					seq++
				}
			}
			earliest(base.Add(st.start()))
			if st.For > 0 {
				earliest(base.Add(st.end()))
			}
			if !st.lasting() || !st.activeAt(offset) {
				continue
			}
			var until time.Time
			if st.For > 0 {
				until = base.Add(st.end())
			}
			for _, k := range st.Kinds() {
				if k == KindDisconnect {
					continue
				}
				eff.copyKind(k, st.Set)
				sources[k] = Active{Kind: k, Source: SourceScenario, Fault: st.Only(k), Until: until}
			}
		}
		seq += cycles * discPerCycle
	}

	for k, e := range s.runtime {
		if !e.until.IsZero() && !now.Before(e.until) {
			delete(s.runtime, k)
			continue
		}
		earliest(e.until)
	}
	for _, k := range Kinds {
		if e, ok := s.runtime[k]; ok {
			eff.copyKind(k, e.set)
			sources[k] = Active{Kind: k, Source: SourceRuntime, Fault: e.set, Until: e.until}
		}
	}

	p := &Snapshot{Faults: eff, DisconnectSeq: seq, validUntil: next}
	for _, k := range Kinds {
		if a, ok := sources[k]; ok {
			p.active = append(p.active, a)
		}
	}
	old := s.snap.Swap(p)
	// Notify only after publishing, so woken readers see the new snapshot.
	if old.Faults != p.Faults || old.DisconnectSeq != p.DisconnectSeq {
		close(s.changed)
		s.changed = make(chan struct{})
	}
	return p
}
