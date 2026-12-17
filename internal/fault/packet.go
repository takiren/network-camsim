package fault

import (
	"math/rand/v2"
	"time"
)

// PacketDecider makes the per-packet decisions for loss and delay. It keeps
// burst state, so use one per RTP stream (session). It is not safe for
// concurrent use.
type PacketDecider struct {
	rng       *rand.Rand
	burstLeft int
}

// NewPacketDecider returns a decider whose random sequence is fully
// determined by seed.
func NewPacketDecider(seed uint64) *PacketDecider {
	return &PacketDecider{rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
}

// Drop reports whether the next packet should be dropped under l. A nil l
// never drops and ends any burst in progress.
//
// Loss events start at random and drop Burst consecutive packets each. The
// start probability is chosen so that the long-run fraction of dropped
// packets equals l.Rate: with burst length B and rate r, a loss event starts
// with probability r / (B(1-r) + r) at each packet not already in a burst.
func (d *PacketDecider) Drop(l *Loss) bool {
	if l == nil {
		d.burstLeft = 0
		return false
	}
	if d.burstLeft > 0 {
		d.burstLeft--
		return true
	}
	if l.Rate <= 0 {
		return false
	}
	b := float64(max(l.Burst, 1))
	p := l.Rate / (b*(1-l.Rate) + l.Rate)
	if p < 1 && d.rng.Float64() >= p {
		return false
	}
	d.burstLeft = int(b) - 1
	return true
}

// Delay returns how long to delay the next packet under dl: Base plus a
// uniform random offset in [-Jitter, +Jitter], clamped at zero. A nil dl
// means no delay. Packets delayed independently can be reordered; keeping
// order is up to the caller.
func (d *PacketDecider) Delay(dl *Delay) time.Duration {
	if dl == nil {
		return 0
	}
	v := dl.Base.D()
	if j := min(dl.Jitter.D(), MaxDelay); j > 0 { // Validate ensures the bound
		v += time.Duration(d.rng.Int64N(2*int64(j)+1)) - j
	}
	return max(v, 0)
}
