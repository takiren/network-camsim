package rtsp

import (
	"context"
	"net"

	"github.com/pion/rtp"

	"github.com/takiren/network-camsim/internal/media"
)

// SessionInfo describes a session to [Mount.NewSessionHook].
type SessionInfo struct {
	// Path is the mount path.
	Path string
	// Label is the mount label (camera name).
	Label string
	// RemoteAddr is the address of the client's RTSP connection.
	RemoteAddr net.Addr
	// Transport is "TCP" or "UDP".
	Transport string
	// Done is closed when the session ends (it is not closed by PAUSE). Use
	// it for state that outlives one PLAY; inside hook calls, select on the
	// ctx argument instead.
	Done <-chan struct{}
}

// SessionHook intercepts the media path of one session: source access unit
// → AccessUnit → RTP packetization → Packets → send. It is the injection
// point for faults (design 8.2).
//
// A hook is created at the session's first PLAY and kept across PAUSE/PLAY.
// Both methods are called from the session's sender goroutine, one at a
// time. Each PLAY starts a new sender; the ctx passed to the methods belongs
// to that sender and is canceled when it stops, i.e. on PAUSE or when the
// session ends (TEARDOWN, disconnect, camera removal, server shutdown).
// PAUSE and session teardown wait for the sender to exit, so a method that
// blocks (e.g. to delay packets) must select on ctx.Done() and return
// promptly once it is canceled. Results returned after cancellation are
// discarded.
type SessionHook interface {
	// AccessUnit is called for each access unit before packetization.
	// Returning false drops it. The hook may change au.PTS (which changes
	// the RTP timestamp only; the NTP time of RTCP sender reports keeps
	// following the source) or replace au.NALUs, but must not modify the
	// shared NALU bytes in place.
	AccessUnit(ctx context.Context, au *media.AccessUnit) bool
	// Packets is called with the RTP packets of one access unit and returns
	// the packets to send (possibly fewer, or after a delay; blocking only
	// delays this session). Packet payloads alias shared source memory and
	// must be copied before being modified. SSRC is set when sending.
	Packets(ctx context.Context, pkts []*rtp.Packet) []*rtp.Packet
}
