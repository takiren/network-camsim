package onvif_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/takiren/network-camsim/internal/onvif"
)

type jpegTestDevice struct{}

func (jpegTestDevice) Info() onvif.DeviceInfo {
	return onvif.DeviceInfo{Name: "slidecam", Manufacturer: "CamSim", Model: "Slide-1", FirmwareVersion: "1.0", SerialNumber: "S1", HardwareID: "H1"}
}
func (jpegTestDevice) Credentials() (onvif.Credentials, bool) { return onvif.Credentials{}, false }
func (jpegTestDevice) Video() onvif.VideoInfo {
	return onvif.VideoInfo{Encoding: "JPEG", Width: 640, Height: 480, FPS: 1, GOPLength: 1}
}
func (jpegTestDevice) ServiceURL(host string, svc onvif.Service) string {
	return "http://" + host + "/onvif/" + string(svc) + "_service"
}
func (jpegTestDevice) StreamURI(host string) string { return "rtsp://" + host + "/slidecam/stream1" }
func (jpegTestDevice) SnapshotURI(host string) string {
	return "http://" + host + "/slidecam/snapshot.jpg"
}
func (jpegTestDevice) Now() time.Time { return time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC) }

func TestMJPEGEncodingResponses(t *testing.T) {
	h := onvif.NewHandler(jpegTestDevice{}, onvif.Options{})

	call := func(body string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://cam.local/onvif/media_service", strings.NewReader(envelope12("", body)))
		req.Header.Set("Content-Type", "application/soap+xml; charset=utf-8")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	t.Run("GetVideoEncoderConfiguration", func(t *testing.T) {
		raw := call(`<trt:GetVideoEncoderConfiguration><trt:ConfigurationToken>VideoEncoderConfig0</trt:ConfigurationToken></trt:GetVideoEncoderConfiguration>`)
		if !strings.Contains(raw, "<tt:Encoding>JPEG</tt:Encoding>") {
			t.Errorf("expected JPEG encoding in:\n%s", raw)
		}
		if strings.Contains(raw, "<tt:H264>") {
			t.Errorf("unexpected <tt:H264> element for JPEG encoding in:\n%s", raw)
		}
	})

	t.Run("GetVideoEncoderConfigurationOptions", func(t *testing.T) {
		raw := call(`<trt:GetVideoEncoderConfigurationOptions><trt:ProfileToken>main</trt:ProfileToken></trt:GetVideoEncoderConfigurationOptions>`)
		if !strings.Contains(raw, "<tt:JPEG>") {
			t.Errorf("expected <tt:JPEG> options in:\n%s", raw)
		}
		if strings.Contains(raw, "<tt:H264>") {
			t.Errorf("unexpected <tt:H264> options for JPEG encoding in:\n%s", raw)
		}
	})
}
