package onvif

import (
	"crypto/sha256"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

// Fixed tokens of the single media profile and its configurations.
const (
	ProfileToken            = "main"
	VideoSourceToken        = "VideoSource0"
	VideoSourceConfigToken  = "VideoSourceConfig0"
	VideoEncoderConfigToken = "VideoEncoderConfig0"
)

// Version reported in GetCapabilities and GetServices.
const (
	versionMajor = 2
	versionMinor = 40
)

// view is the data passed to response templates.
type view struct {
	Now time.Time

	Info         DeviceInfo
	Hostname     string
	Scopes       []string
	MAC          string
	IPv4         string
	PrefixLength int

	DeviceXAddr       string
	MediaXAddr        string
	VersionMajor      int
	VersionMinor      int
	CapDevice         bool
	CapMedia          bool
	IncludeCapability bool

	ProfileToken     string
	ProfileName      string
	VideoSourceToken string
	VSCToken         string
	VECToken         string
	Video            VideoInfo
	FrameRateLimit   int
	HasSnapshot      bool
	StreamURI        string
	SnapshotURI      string
}

func (h *Handler) newView(c *call) *view {
	video := h.dev.Video()
	frl := int(math.Round(video.FPS))
	if frl < 1 {
		frl = 1
	}
	if video.GOPLength <= 0 {
		video.GOPLength = frl
	}
	if video.BitrateKbps <= 0 {
		video.BitrateKbps = 4096
	}
	if video.Encoding == "" {
		video.Encoding = "H264"
	}
	if video.H264Profile == "" {
		video.H264Profile = "Main"
	}
	snap := h.dev.SnapshotURI(c.host)
	return &view{
		Now:              c.now.UTC(),
		Info:             h.dev.Info(),
		DeviceXAddr:      h.dev.ServiceURL(c.host, ServiceDevice),
		MediaXAddr:       h.dev.ServiceURL(c.host, ServiceMedia),
		VersionMajor:     versionMajor,
		VersionMinor:     versionMinor,
		ProfileToken:     ProfileToken,
		ProfileName:      ProfileToken,
		VideoSourceToken: VideoSourceToken,
		VSCToken:         VideoSourceConfigToken,
		VECToken:         VideoEncoderConfigToken,
		Video:            video,
		FrameRateLimit:   frl,
		HasSnapshot:      snap != "",
		SnapshotURI:      snap,
	}
}

var deviceActions = map[string]*actionDef{
	"GetSystemDateAndTime":   {fn: plain, preAuth: true},
	"GetCapabilities":        {fn: getCapabilities, preAuth: true},
	"GetServices":            {fn: getServices, preAuth: true},
	"GetServiceCapabilities": {fn: plain, preAuth: true},
	"GetHostname":            {fn: getHostname, preAuth: true},
	"GetDeviceInformation":   {fn: plain},
	"GetScopes":              {fn: getScopes},
	"GetNetworkInterfaces":   {fn: getNetworkInterfaces},
	"GetDNS":                 {fn: plain},
	"GetNTP":                 {fn: plain},
}

var mediaActions = map[string]*actionDef{
	"GetServiceCapabilities":              {fn: plain},
	"GetProfiles":                         {fn: plain},
	"GetProfile":                          {fn: withProfile},
	"GetStreamUri":                        {fn: getStreamURI},
	"GetSnapshotUri":                      {fn: getSnapshotURI},
	"GetVideoSources":                     {fn: plain},
	"GetVideoSourceConfigurations":        {fn: plain},
	"GetVideoSourceConfiguration":         {fn: withConfig(VideoSourceConfigToken)},
	"GetVideoEncoderConfigurations":       {fn: plain},
	"GetVideoEncoderConfiguration":        {fn: withConfig(VideoEncoderConfigToken)},
	"GetVideoEncoderConfigurationOptions": {fn: getVideoEncoderConfigurationOptions},
}

// plain handles actions whose response needs only the common view.
func plain(h *Handler, c *call) (*view, error) {
	return h.newView(c), nil
}

func getCapabilities(h *Handler, c *call) (*view, error) {
	v := h.newView(c)
	cats := c.req.body.children("Category")
	if len(cats) == 0 {
		v.CapDevice, v.CapMedia = true, true
	}
	for _, n := range cats {
		switch strings.TrimSpace(n.Text) {
		case "All", "":
			v.CapDevice, v.CapMedia = true, true
		case "Device":
			v.CapDevice = true
		case "Media":
			v.CapMedia = true
		default:
			return nil, &Fault{
				Code:     CodeReceiver,
				Subcodes: []string{"ActionNotSupported", "NoSuchService"},
				Reason:   "The requested WSDL service category is not supported by the device",
			}
		}
	}
	return v, nil
}

func getServices(h *Handler, c *call) (*view, error) {
	v := h.newView(c)
	v.IncludeCapability = parseBool(c.req.body.value("IncludeCapability"))
	return v, nil
}

func getHostname(h *Handler, c *call) (*view, error) {
	v := h.newView(c)
	v.Hostname = v.Info.Name
	return v, nil
}

func getScopes(h *Handler, c *call) (*view, error) {
	v := h.newView(c)
	v.Scopes = []string{
		"onvif://www.onvif.org/type/video_encoder",
		"onvif://www.onvif.org/Profile/Streaming",
	}
	if v.Info.Model != "" {
		v.Scopes = append(v.Scopes, "onvif://www.onvif.org/hardware/"+url.PathEscape(v.Info.Model))
	}
	if v.Info.Name != "" {
		v.Scopes = append(v.Scopes, "onvif://www.onvif.org/name/"+url.PathEscape(v.Info.Name))
	}
	v.Scopes = append(v.Scopes, v.Info.Scopes...)
	return v, nil
}

func getNetworkInterfaces(h *Handler, c *call) (*view, error) {
	v := h.newView(c)
	v.MAC = v.Info.MACAddress
	if v.MAC == "" {
		v.MAC = macFromName(v.Info.Name)
	}
	v.IPv4 = v.Info.IPv4Address
	if v.IPv4 == "" {
		v.IPv4 = localIPv4(c.r)
	}
	v.PrefixLength = v.Info.IPv4PrefixLength
	if v.PrefixLength <= 0 {
		v.PrefixLength = 24
	}
	return v, nil
}

// macFromName derives a stable locally administered unicast MAC address.
func macFromName(name string) string {
	sum := sha256.Sum256([]byte("camsim/" + name))
	sum[0] = sum[0]&0xfc | 0x02
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", sum[0], sum[1], sum[2], sum[3], sum[4], sum[5])
}

func checkProfile(c *call) error {
	if c.req.body.value("ProfileToken") != ProfileToken {
		return errInvalidArgVal("NoProfile", "The requested profile token does not exist")
	}
	return nil
}

func withProfile(h *Handler, c *call) (*view, error) {
	if err := checkProfile(c); err != nil {
		return nil, err
	}
	return h.newView(c), nil
}

func withConfig(token string) actionFunc {
	return func(h *Handler, c *call) (*view, error) {
		if c.req.body.value("ConfigurationToken") != token {
			return nil, errInvalidArgVal("NoConfig", "The requested configuration does not exist")
		}
		return h.newView(c), nil
	}
}

func getStreamURI(h *Handler, c *call) (*view, error) {
	if err := checkProfile(c); err != nil {
		return nil, err
	}
	// RTP-Unicast over UDP, RTSP or HTTP all get the same RTSP URL (the RTSP
	// server negotiates the transport). Multicast is not supported.
	if c.req.body.value("StreamSetup", "Stream") == "RTP-Multicast" {
		return nil, errInvalidArgVal("InvalidStreamSetup", "RTP multicast is not supported")
	}
	v := h.newView(c)
	v.StreamURI = h.dev.StreamURI(c.host)
	return v, nil
}

func getSnapshotURI(h *Handler, c *call) (*view, error) {
	if err := checkProfile(c); err != nil {
		return nil, err
	}
	v := h.newView(c)
	if !v.HasSnapshot {
		return nil, ErrActionNotSupported()
	}
	return v, nil
}

func getVideoEncoderConfigurationOptions(h *Handler, c *call) (*view, error) {
	if t := c.req.body.value("ConfigurationToken"); t != "" && t != VideoEncoderConfigToken {
		return nil, errInvalidArgVal("NoConfig", "The requested configuration does not exist")
	}
	if t := c.req.body.value("ProfileToken"); t != "" && t != ProfileToken {
		return nil, errInvalidArgVal("NoProfile", "The requested profile token does not exist")
	}
	return h.newView(c), nil
}

func parseBool(s string) bool {
	return s == "true" || s == "1"
}
