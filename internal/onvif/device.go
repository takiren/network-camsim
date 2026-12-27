package onvif

import "time"

// Service identifies an ONVIF service exposed by the handler.
type Service string

// Services served by this package. Media2 (ver20) is intentionally not
// advertised, see docs/design.md 7.1.
const (
	ServiceDevice Service = "device"
	ServiceMedia  Service = "media"
)

// Device is the view of a simulated camera that the ONVIF handler needs.
// The camera layer implements it. All methods are called per request and must
// be safe for concurrent use; implementations may return values that change
// at runtime (e.g. credentials updated through the control API).
type Device interface {
	// Info returns the static identity of the device.
	Info() DeviceInfo

	// Credentials returns the ONVIF user and password. When enabled is false
	// authentication is disabled (`auth: none`) and every action is served
	// without credentials.
	Credentials() (cred Credentials, enabled bool)

	// Video describes the single video stream exposed as profile "main".
	Video() VideoInfo

	// ServiceURL returns the XAddr of the given service. host is the HTTP Host
	// of the request exactly as the client sent it (it may include a port),
	// or the local address of the connection when the request had no Host.
	ServiceURL(host string, svc Service) string

	// StreamURI returns the RTSP URL of the main stream for the given host.
	StreamURI(host string) string

	// SnapshotURI returns the JPEG snapshot URL for the given host, or "" if
	// the camera has no snapshot. In the latter case GetSnapshotUri answers
	// ter:ActionNotSupported and the snapshot capability is reported false.
	SnapshotURI(host string) string

	// Now returns the current time of the device clock. Hooks.ClockOffset is
	// added on top of it.
	Now() time.Time
}

// DeviceInfo is returned by GetDeviceInformation, GetScopes, GetHostname and
// GetNetworkInterfaces.
type DeviceInfo struct {
	// Name is the camera name. It is used as hostname and in the
	// onvif://www.onvif.org/name/ scope.
	Name            string
	Manufacturer    string
	Model           string
	FirmwareVersion string
	SerialNumber    string
	HardwareID      string

	// Scopes are extra scope URIs (e.g. onvif://www.onvif.org/location/gate)
	// added after the generated type, profile, hardware and name scopes.
	Scopes []string

	// MACAddress is reported by GetNetworkInterfaces. When empty a locally
	// administered address is derived from Name.
	MACAddress string
	// IPv4Address and IPv4PrefixLength are reported by GetNetworkInterfaces.
	// When IPv4Address is empty the local address of the connection is used;
	// a zero prefix length is reported as 24.
	IPv4Address      string
	IPv4PrefixLength int
}

// VideoInfo describes the video stream of the camera.
type VideoInfo struct {
	// Encoding is "H264" or "JPEG". Empty means "H264".
	Encoding string
	Width    int
	Height   int
	// FPS is the frame rate of the source. It is reported as is in
	// VideoSource/Framerate and rounded in FrameRateLimit.
	FPS float64
	// GOPLength is the number of frames between IDR frames (GovLength).
	GOPLength int
	// BitrateKbps is reported as BitrateLimit. Zero is reported as 4096.
	BitrateKbps int
	// H264Profile is one of Baseline, Main, Extended or High. Empty means Main.
	H264Profile string
}

// Credentials is a user name and password pair.
type Credentials struct {
	Username string
	Password string
}
