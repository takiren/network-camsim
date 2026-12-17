package fault

import (
	"math"
	"testing"
	"time"
)

func TestDropDeterministic(t *testing.T) {
	l := &Loss{Rate: 0.3, Burst: 2}
	a, b := NewPacketDecider(42), NewPacketDecider(42)
	for i := range 1000 {
		if a.Drop(l) != b.Drop(l) {
			t.Fatalf("diverged at %d", i)
		}
	}
}

func TestDropEdgeRates(t *testing.T) {
	d := NewPacketDecider(1)
	for range 100 {
		if d.Drop(nil) || d.Drop(&Loss{Rate: 0}) {
			t.Fatal("dropped with no loss")
		}
		if !d.Drop(&Loss{Rate: 1, Burst: 3}) {
			t.Fatal("rate 1 must always drop")
		}
	}
}

func TestDropRateAndBurst(t *testing.T) {
	for _, l := range []*Loss{{Rate: 0.05}, {Rate: 0.2, Burst: 5}, {Rate: 0.5, Burst: 3}} {
		d := NewPacketDecider(7)
		const n = 200000
		dropped, run := 0, 0
		var runs []int
		for range n {
			if d.Drop(l) {
				dropped++
				run++
				continue
			}
			if run > 0 {
				runs = append(runs, run)
				run = 0
			}
		}
		if got := float64(dropped) / n; math.Abs(got-l.Rate) > 0.01 {
			t.Errorf("%+v: loss fraction %.4f", l, got)
		}
		b := max(l.Burst, 1)
		for _, r := range runs {
			if r%b != 0 {
				t.Fatalf("%+v: run of %d is not a multiple of burst %d", l, r, b)
			}
		}
	}
}

func TestDropNilEndsBurst(t *testing.T) {
	d := NewPacketDecider(1)
	if !d.Drop(&Loss{Rate: 1, Burst: 10}) {
		t.Fatal("want drop")
	}
	if d.Drop(nil) || d.Drop(&Loss{Rate: 0}) {
		t.Fatal("burst must end when loss is removed")
	}
}

func TestDelay(t *testing.T) {
	d := NewPacketDecider(3)
	if d.Delay(nil) != 0 {
		t.Fatal("nil delay")
	}
	if got := d.Delay(&Delay{Base: Duration(100 * time.Millisecond)}); got != 100*time.Millisecond {
		t.Fatalf("got %v", got)
	}
	dl := &Delay{Base: Duration(100 * time.Millisecond), Jitter: Duration(20 * time.Millisecond)}
	var sum time.Duration
	lo, hi := time.Hour, time.Duration(0)
	const n = 20000
	for range n {
		v := d.Delay(dl)
		lo, hi = min(lo, v), max(hi, v)
		sum += v
	}
	if lo < 80*time.Millisecond || hi > 120*time.Millisecond {
		t.Fatalf("out of range: [%v, %v]", lo, hi)
	}
	if lo > 81*time.Millisecond || hi < 119*time.Millisecond {
		t.Fatalf("range not covered: [%v, %v]", lo, hi)
	}
	if mean := sum / n; mean < 99*time.Millisecond || mean > 101*time.Millisecond {
		t.Fatalf("mean %v", mean)
	}
	// Large jitter is clamped at zero.
	for range 1000 {
		if d.Delay(&Delay{Base: Duration(time.Millisecond), Jitter: Duration(time.Second)}) < 0 {
			t.Fatal("negative delay")
		}
	}
	// Same seed, same sequence.
	a, b := NewPacketDecider(9), NewPacketDecider(9)
	for range 100 {
		if a.Delay(dl) != b.Delay(dl) {
			t.Fatal("not deterministic")
		}
	}
}

// TestDelayHugeJitter: values Validate rejects must not panic either.
func TestDelayHugeJitter(t *testing.T) {
	d := NewPacketDecider(1)
	for range 100 {
		if v := d.Delay(&Delay{Jitter: math.MaxInt64}); v < 0 || v > MaxDelay {
			t.Fatalf("delay = %v", v)
		}
	}
}
