package rtsp

import (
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
	// Done is closed when the session ends. A hook that blocks (e.g. to
	// delay packets) must return promptly once Done is closed.
	Done <-chan struct{}
}

// SessionHook intercepts the media path of one session: source access unit
// → AccessUnit → RTP packetization → Packets → send. It is the injection
// point for faults (design 8.2). Both methods are called from the session's
// sender goroutine, one at a time.
type SessionHook interface {
	// AccessUnit is called for each access unit before packetization.
	// Returning false drops it. The hook may change au.PTS or replace
	// au.NALUs, but must not modify the shared NALU bytes in place.
	AccessUnit(au *media.AccessUnit) bool
	// Packets is called with the RTP packets of one access unit and returns
	// the packets to send (possibly fewer, or after a delay; blocking only
	// delays this session). Packet payloads alias shared source memory and
	// must be copied before being modified. SSRC is set when sending.
	Packets(pkts []*rtp.Packet) []*rtp.Packet
}
