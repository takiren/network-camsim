package fault

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/takiren/network-camsim/internal/fault/fakeclock"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func newTestState() (*State, *fakeclock.Clock) {
	c := fakeclock.New(t0)
	return NewState(c), c
}

func sec(n int) Duration { return Duration(time.Duration(n) * time.Second) }

func kindsOf(as []Active) []Kind {
	var out []Kind
	for _, a := range as {
		out = append(out, a.Kind)
	}
	return out
}

func TestStateEmpty(t *testing.T) {
	s, _ := newTestState()
	if p := s.Snapshot(); !p.Faults.IsEmpty() || p.DisconnectSeq != 0 {
		t.Fatalf("got %+v", p)
	}
	if a := s.Active(); len(a) != 0 {
		t.Fatalf("got %+v", a)
	}
}

func TestInjectExpires(t *testing.T) {
	s, c := newTestState()
	loss := &Loss{Rate: 0.05}
	if err := s.Inject(Injection{Set: Set{Loss: loss, Freeze: &Freeze{}}, For: sec(30)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Inject(Injection{Set: Set{AuthFail: &AuthFail{}}}); err != nil {
		t.Fatal(err)
	}
	p := s.Snapshot()
	if p.Faults.Loss != loss || p.Faults.Freeze == nil || p.Faults.AuthFail == nil {
		t.Fatalf("got %+v", p.Faults)
	}

	c.Advance(5 * time.Second)
	act := s.Active()
	want := []Active{
		{Kind: KindFreeze, Source: SourceRuntime, Fault: Set{Freeze: p.Faults.Freeze}, Until: t0.Add(30 * time.Second), Remaining: sec(25)},
		{Kind: KindLoss, Source: SourceRuntime, Fault: Set{Loss: loss}, Until: t0.Add(30 * time.Second), Remaining: sec(25)},
		{Kind: KindAuthFail, Source: SourceRuntime, Fault: Set{AuthFail: p.Faults.AuthFail}},
	}
	if !reflect.DeepEqual(act, want) {
		t.Fatalf("got %+v\nwant %+v", act, want)
	}

	c.Advance(25*time.Second - 1)
	if s.Snapshot().Faults.Loss == nil {
		t.Fatal("expired too early")
	}
	c.Advance(1)
	p = s.Snapshot()
	if p.Faults.Loss != nil || p.Faults.Freeze != nil || p.Faults.AuthFail == nil {
		t.Fatalf("got %+v", p.Faults)
	}
	if got := kindsOf(s.Active()); !reflect.DeepEqual(got, []Kind{KindAuthFail}) {
		t.Fatalf("got %v", got)
	}
}

func TestInjectReplacesSameKind(t *testing.T) {
	s, c := newTestState()
	_ = s.Inject(Injection{Set: Set{Loss: &Loss{Rate: 0.1}}, For: sec(10)})
	c.Advance(5 * time.Second)
	l2 := &Loss{Rate: 0.2}
	_ = s.Inject(Injection{Set: Set{Loss: l2}, For: sec(10)})
	c.Advance(6 * time.Second) // first injection would have expired here
	if got := s.Snapshot().Faults.Loss; got != l2 {
		t.Fatalf("got %+v", got)
	}
	c.Advance(4 * time.Second)
	if got := s.Snapshot().Faults.Loss; got != nil {
		t.Fatalf("got %+v", got)
	}
}

func TestInjectInvalid(t *testing.T) {
	s, _ := newTestState()
	if err := s.Inject(Injection{Set: Set{Loss: &Loss{Rate: 2}}}); err == nil {
		t.Fatal("want error")
	}
	if err := s.SetScenario(Scenario{Steps: []Step{{}}}); err == nil {
		t.Fatal("want error")
	}
}

func TestClear(t *testing.T) {
	s, c := newTestState()
	_ = s.SetScenario(Scenario{Steps: []Step{{Set: Set{Freeze: &Freeze{}}}}})
	_ = s.Inject(Injection{Set: Set{Loss: &Loss{Rate: 0.1}}})
	c.Advance(time.Second)
	s.Clear()
	p := s.Snapshot()
	if p.Faults.Loss != nil || p.Faults.Freeze == nil {
		t.Fatalf("Clear must remove runtime faults only, got %+v", p.Faults)
	}
	_ = s.SetScenario(Scenario{})
	if p := s.Snapshot(); !p.Faults.IsEmpty() {
		t.Fatalf("got %+v", p.Faults)
	}
}

func TestScenarioDesignExampleLoop(t *testing.T) {
	s, c := newTestState()
	off := &Offline{Mode: OfflineRefuse}
	loss := &Loss{Rate: 0.05}
	sc := Scenario{Loop: true, Steps: []Step{
		{After: sec(60), Set: Set{Offline: off}, For: sec(30)},
		{After: sec(120), Set: Set{Loss: loss}, For: sec(60)},
	}}
	if err := s.SetScenario(sc); err != nil {
		t.Fatal(err)
	}
	// Cycle is 180s. Check two cycles at interesting offsets.
	type exp struct {
		at      int // seconds since start
		offline bool
		loss    bool
	}
	checks := []exp{
		{0, false, false}, {59, false, false}, {60, true, false}, {89, true, false},
		{90, false, false}, {119, false, false}, {120, false, true}, {179, false, true},
		{180, false, false}, {240, true, false}, {270, false, false}, {300, false, true},
		{359, false, true}, {360, false, false}, {180*10 + 65, true, false},
	}
	elapsed := 0
	for _, e := range checks {
		c.Advance(time.Duration(e.at-elapsed) * time.Second)
		elapsed = e.at
		p := s.Snapshot()
		if (p.Faults.Offline == off) != e.offline || (p.Faults.Loss == loss) != e.loss {
			t.Fatalf("t=%ds: got offline=%v loss=%v", e.at, p.Faults.Offline, p.Faults.Loss)
		}
	}
	// At 1865s (cycle 10, offset 65) offline ends at offset 90.
	act := s.Active()
	if len(act) != 1 || act[0].Source != SourceScenario || act[0].Remaining != sec(25) ||
		!act[0].Until.Equal(t0.Add((1800+90)*time.Second)) {
		t.Fatalf("got %+v", act)
	}
}

func TestScenarioNoLoopForever(t *testing.T) {
	s, c := newTestState()
	_ = s.SetScenario(Scenario{Steps: []Step{
		{After: sec(10), Set: Set{Freeze: &Freeze{}}},
		{After: sec(20), Set: Set{IDROnly: &IDROnly{}}, For: sec(5)},
	}})
	c.Advance(10 * time.Second)
	if s.Snapshot().Faults.Freeze == nil {
		t.Fatal("freeze not active")
	}
	c.Advance(12 * time.Second)
	if p := s.Snapshot(); p.Faults.IDROnly == nil {
		t.Fatal("idr_only not active")
	}
	c.Advance(time.Hour)
	p := s.Snapshot()
	if p.Faults.Freeze == nil || p.Faults.IDROnly != nil {
		t.Fatalf("got %+v", p.Faults)
	}
	if !p.validUntil.IsZero() {
		t.Fatalf("no further change expected, validUntil=%v", p.validUntil)
	}
	act := s.Active()
	if len(act) != 1 || !act[0].Until.IsZero() || act[0].Remaining != 0 {
		t.Fatalf("got %+v", act)
	}
}

func TestScenarioOverlapLaterStepWins(t *testing.T) {
	s, c := newTestState()
	l1, l2 := &Loss{Rate: 0.1}, &Loss{Rate: 0.2}
	_ = s.SetScenario(Scenario{Steps: []Step{
		{Set: Set{Loss: l1}, For: sec(100)},
		{After: sec(10), Set: Set{Loss: l2}, For: sec(10)},
	}})
	c.Advance(15 * time.Second)
	if got := s.Snapshot().Faults.Loss; got != l2 {
		t.Fatalf("got %+v", got)
	}
	c.Advance(5 * time.Second)
	if got := s.Snapshot().Faults.Loss; got != l1 {
		t.Fatalf("got %+v", got)
	}
}

func TestRuntimeOverridesScenario(t *testing.T) {
	s, c := newTestState()
	ls, lr := &Loss{Rate: 0.1}, &Loss{Rate: 0.5}
	_ = s.SetScenario(Scenario{Steps: []Step{{Set: Set{Loss: ls, Freeze: &Freeze{}}, For: sec(100)}}})
	_ = s.Inject(Injection{Set: Set{Loss: lr}, For: sec(10)})
	p := s.Snapshot()
	if p.Faults.Loss != lr || p.Faults.Freeze == nil {
		t.Fatalf("got %+v", p.Faults)
	}
	act := s.Active()
	if len(act) != 2 || act[0].Kind != KindFreeze || act[0].Source != SourceScenario ||
		act[1].Kind != KindLoss || act[1].Source != SourceRuntime || act[1].Remaining != sec(10) {
		t.Fatalf("got %+v", act)
	}
	c.Advance(10 * time.Second)
	if got := s.Snapshot().Faults.Loss; got != ls {
		t.Fatalf("scenario fault should show again, got %+v", got)
	}
}

func TestDisconnectSeq(t *testing.T) {
	s, c := newTestState()
	_ = s.SetScenario(Scenario{Loop: true, Steps: []Step{
		{After: sec(10), Set: Set{Disconnect: &Disconnect{}, Freeze: &Freeze{}}, For: sec(5)},
		{After: sec(20), Set: Set{Disconnect: &Disconnect{}}},
		{After: sec(25), Set: Set{AuthFail: &AuthFail{}}, For: sec(5)},
	}})
	// Cycle is 30s; two disconnects per cycle at offsets 10 and 20.
	steps := []struct {
		advance time.Duration
		seq     uint64
	}{
		{9 * time.Second, 0}, {time.Second, 1}, {9 * time.Second, 1}, {time.Second, 2},
		{10 * time.Second, 2}, // t=30, new cycle
		{10 * time.Second, 3}, {10 * time.Second, 4},
		{300 * time.Second, 24}, // t=350: 11 full cycles (22) + offset 20 (2)
	}
	for i, st := range steps {
		c.Advance(st.advance)
		if got := s.Snapshot().DisconnectSeq; got != st.seq {
			t.Fatalf("step %d: seq=%d want %d", i, got, st.seq)
		}
	}
	if s.Snapshot().Faults.Disconnect != nil {
		t.Fatal("Faults.Disconnect must stay nil")
	}
	_ = s.Inject(Injection{Set: Set{Disconnect: &Disconnect{}}})
	if got := s.Snapshot().DisconnectSeq; got != 25 {
		t.Fatalf("seq=%d", got)
	}
	for _, a := range s.Active() {
		if a.Kind == KindDisconnect {
			t.Fatal("disconnect must not be listed as active")
		}
	}
}

func TestChangedFiresOnInjectAndExpiry(t *testing.T) {
	s, c := newTestState()
	ch := s.Changed()
	_ = s.Inject(Injection{Set: Set{Freeze: &Freeze{}}, For: sec(1)})
	select {
	case <-ch:
	default:
		t.Fatal("Changed not closed on Inject")
	}
	ch = s.Changed()
	c.Advance(time.Second)
	select {
	case <-ch:
		t.Fatal("closed before anyone observed the expiry")
	default:
	}
	s.Snapshot()
	select {
	case <-ch:
	default:
		t.Fatal("Changed not closed on expiry")
	}
}

func TestRunNotifiesScheduledChange(t *testing.T) {
	s, c := newTestState()
	_ = s.SetScenario(Scenario{Steps: []Step{{After: sec(60), Set: Set{Freeze: &Freeze{}}, For: sec(30)}}})
	// Drain the wake left by SetScenario so that Run registers exactly one
	// timer and then parks on it. Every Advance below happens only after
	// Run is parked, so no timer is registered against an advanced clock.
	<-s.wake
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { s.Run(ctx) })
	defer func() {
		cancel()
		wg.Wait()
	}()

	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second): // failure guard only
			t.Fatal("Changed not closed")
		}
	}

	c.BlockUntilWaiters(1)
	ch := s.Changed()
	c.Advance(60 * time.Second)
	wait(ch)
	if s.snap.Load().Faults.Freeze == nil {
		t.Fatal("freeze not active")
	}
	c.BlockUntilWaiters(1)
	ch = s.Changed()
	c.Advance(30 * time.Second)
	wait(ch)
	if !s.snap.Load().Faults.IsEmpty() {
		t.Fatal("freeze not cleared")
	}
}

func TestConcurrentAccess(_ *testing.T) {
	s, c := newTestState()
	_ = s.SetScenario(Scenario{Loop: true, Steps: []Step{{After: sec(1), Set: Set{Freeze: &Freeze{}}, For: sec(1)}}})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 1000 {
				_ = s.Snapshot().Faults.Freeze
			}
		})
	}
	wg.Go(func() {
		for range 200 {
			c.Advance(100 * time.Millisecond)
			_ = s.Inject(Injection{Set: Set{Loss: &Loss{Rate: 0.1}}, For: sec(1)})
			_ = s.Active()
		}
	})
	wg.Wait()
}

func TestDisconnectSeqMonotonicAcrossSetScenario(t *testing.T) {
	s, _ := newTestState()
	sc := Scenario{Steps: []Step{{Set: Set{Disconnect: &Disconnect{}}}}}
	if err := s.SetScenario(sc); err != nil {
		t.Fatal(err)
	}
	if got := s.Snapshot().DisconnectSeq; got != 1 {
		t.Fatalf("seq=%d", got)
	}
	// Setting it again fires a second disconnect and notifies.
	ch := s.Changed()
	_ = s.SetScenario(sc)
	if got := s.Snapshot().DisconnectSeq; got != 2 {
		t.Fatalf("seq=%d", got)
	}
	select {
	case <-ch:
	default:
		t.Fatal("Changed not closed")
	}
	// Stopping the scenario must not decrease the sequence.
	_ = s.Inject(Injection{Set: Set{Disconnect: &Disconnect{}}})
	_ = s.SetScenario(Scenario{})
	if got := s.Snapshot().DisconnectSeq; got != 3 {
		t.Fatalf("seq=%d", got)
	}
}

func TestPeriodicDisconnect(t *testing.T) {
	// The documented "disconnect every 10 seconds" scenario.
	s, c := newTestState()
	if err := s.SetScenario(Scenario{Loop: true, Steps: []Step{{Set: Set{Disconnect: &Disconnect{}}, For: sec(10)}}}); err != nil {
		t.Fatal(err)
	}
	for i := uint64(1); i <= 5; i++ {
		if got := s.Snapshot().DisconnectSeq; got != i {
			t.Fatalf("seq=%d want %d", got, i)
		}
		if !s.Snapshot().Faults.IsEmpty() {
			t.Fatal("disconnect must not leave a lasting fault")
		}
		c.Advance(10 * time.Second)
	}
}
