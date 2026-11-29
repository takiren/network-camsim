// Package client is the Control API client used by the camsim CLI.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/takiren/network-camsim/internal/api"
	"github.com/takiren/network-camsim/internal/config"
)

// DefaultAPI is the API address used when neither --api nor CAMSIM_API is
// set.
const DefaultAPI = "http://127.0.0.1:9000"

// EnvAPI is the environment variable naming the API address.
const EnvAPI = "CAMSIM_API"

// defaultTimeout bounds a whole request. Adding many cameras at once takes
// a while, so it is generous.
const defaultTimeout = 2 * time.Minute

// ErrUnreachable is returned (wrapped) when the API cannot be reached at all,
// as opposed to the API answering with an error.
var ErrUnreachable = errors.New("cannot connect to the camsim API")

// APIError is an error response of the API.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s (HTTP %d)", e.Message, e.StatusCode)
}

// ResolveAPI returns the API address to use: flag if not empty, else
// $CAMSIM_API if not empty, else DefaultAPI.
func ResolveAPI(flag string) string {
	if flag != "" {
		return flag
	}
	if env := os.Getenv(EnvAPI); env != "" {
		return env
	}
	return DefaultAPI
}

// Client talks to the Control API of one daemon.
type Client struct {
	base *url.URL
	hc   *http.Client
}

// New returns a client for the API at addr, either a URL
// ("http://host:port") or a bare "host:port". hc may be nil.
func New(addr string, hc *http.Client) (*Client, error) {
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	u, err := url.Parse(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid API address %q: %w", addr, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid API address %q: want http://host:port", addr)
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if hc == nil {
		hc = &http.Client{Timeout: defaultTimeout}
	}
	return &Client{base: u, hc: hc}, nil
}

// Status returns the overall status and the camera list.
func (c *Client) Status(ctx context.Context) (*api.Status, error) {
	var st api.Status
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/status", nil, nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// Cameras returns the camera list.
func (c *Client) Cameras(ctx context.Context) ([]api.Camera, error) {
	var l api.CameraList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/cameras", nil, nil, &l); err != nil {
		return nil, err
	}
	return l.Cameras, nil
}

// Camera returns the details of one camera.
func (c *Client) Camera(ctx context.Context, name string) (*api.CameraDetail, error) {
	var d api.CameraDetail
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/cameras/"+url.PathEscape(name), nil, nil, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// AddCameras adds the cameras described by specs (configuration file
// format, count allowed) and returns the cameras that were added.
func (c *Client) AddCameras(ctx context.Context, specs []config.CameraSpec) ([]api.Camera, error) {
	body, err := specsJSON(specs)
	if err != nil {
		return nil, err
	}
	var l api.CameraList
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/cameras", nil, body, &l); err != nil {
		return nil, err
	}
	return l.Cameras, nil
}

// RemoveCamera removes the camera with the given name.
func (c *Client) RemoveCamera(ctx context.Context, name string) error {
	var r api.Removed
	return c.doJSON(ctx, http.MethodDelete, "/api/v1/cameras/"+url.PathEscape(name), nil, nil, &r)
}

// RemoveMatching removes every camera whose name matches the glob pattern
// and returns their names (possibly none).
func (c *Client) RemoveMatching(ctx context.Context, pattern string) ([]string, error) {
	var r api.Removed
	q := url.Values{"match": {pattern}}
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/cameras", q, nil, &r); err != nil {
		return nil, err
	}
	return r.Removed, nil
}

// Config returns the current state in the configuration file format (YAML).
func (c *Client) Config(ctx context.Context) ([]byte, error) {
	resp, err := c.do(ctx, http.MethodGet, "/api/v1/config", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	return data, nil
}

// specsJSON encodes specs as JSON in the configuration file format. The
// spec types define their encoding for YAML only (auth: none, raw faults),
// so they go through YAML first.
func specsJSON(specs []config.CameraSpec) ([]byte, error) {
	y, err := yaml.Marshal(specs)
	if err != nil {
		return nil, fmt.Errorf("encode cameras: %w", err)
	}
	var v any
	if err := yaml.Unmarshal(y, &v); err != nil {
		return nil, fmt.Errorf("encode cameras: %w", err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode cameras: %w", err)
	}
	return b, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, q url.Values, body []byte, out any) error {
	resp, err := c.do(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response of %s %s: %w", method, path, err)
	}
	return nil
}

// do sends a request and returns the response if its status is 2xx. Other
// statuses become an *APIError; transport failures wrap ErrUnreachable.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body []byte) (*http.Response, error) {
	u := *c.base
	u.Path += path
	u.RawQuery = q.Encode()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w at %s: %w", ErrUnreachable, c.base, err)
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	msg := strings.TrimSpace(string(data))
	var e api.Error
	if json.Unmarshal(data, &e) == nil && e.Error != "" {
		msg = e.Error
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return nil, &APIError{StatusCode: resp.StatusCode, Message: msg}
}
