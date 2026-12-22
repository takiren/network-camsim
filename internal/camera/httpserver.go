package camera

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// httpServer is a running HTTP server. It is used for the shared server of
// path mode and, in ip and port mode, for a single camera's handler
// (newHTTPHandler).
type httpServer struct {
	ln   net.Listener
	srv  *http.Server
	done chan struct{}
}

// startHTTPServer listens on addr and serves h until close.
func startHTTPServer(addr string, h http.Handler, log *slog.Logger) (*httpServer, error) {
	if log == nil {
		log = slog.Default()
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}
	s := &httpServer{
		ln: ln,
		srv: &http.Server{
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       2 * time.Minute,
			ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
		},
		done: make(chan struct{}),
	}
	go func() {
		defer close(s.done)
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server stopped", "addr", ln.Addr().String(), "err", err)
		}
	}()
	return s, nil
}

func (s *httpServer) addr() net.Addr { return s.ln.Addr() }

func (s *httpServer) port() int {
	if a, ok := s.ln.Addr().(*net.TCPAddr); ok {
		return a.Port
	}
	return 0
}

// close stops the server immediately, closing open connections.
func (s *httpServer) close() {
	_ = s.srv.Close()
	<-s.done
}

// sharedHTTP is the HTTP server of path mode, shared by all cameras.
type sharedHTTP struct {
	*httpServer
	router *pathRouter
}

func startSharedHTTP(addr string, log *slog.Logger) (*sharedHTTP, error) {
	rt := &pathRouter{cams: make(map[string]http.Handler)}
	s, err := startHTTPServer(addr, rt, log)
	if err != nil {
		return nil, err
	}
	return &sharedHTTP{httpServer: s, router: rt}, nil
}

// pathRouter dispatches path-mode HTTP requests to the camera named in the
// path: "/onvif/<name>/<service>" and "/<name>/snapshot.jpg". Camera names
// cannot contain "." (config.ValidateName), so the two forms never collide.
// Unknown cameras get 404. Cameras are added and removed at run time.
type pathRouter struct {
	mu   sync.RWMutex
	cams map[string]http.Handler
}

func (rt *pathRouter) add(name string, h http.Handler) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.cams[name] = h
}

func (rt *pathRouter) remove(name string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	delete(rt.cams, name)
}

func (rt *pathRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var h http.Handler
	if name, ok := pathCameraName(r.URL.Path); ok {
		rt.mu.RLock()
		h = rt.cams[name]
		rt.mu.RUnlock()
	}
	if h == nil {
		http.NotFound(w, r)
		return
	}
	h.ServeHTTP(w, r)
}

// pathCameraName returns the camera named in a path-mode HTTP path.
func pathCameraName(p string) (string, bool) {
	seg := strings.Split(strings.TrimPrefix(p, "/"), "/")
	switch {
	case len(seg) == 3 && seg[0] == "onvif" && seg[1] != "":
		return seg[1], true
	case len(seg) == 2 && seg[1] == "snapshot.jpg" && seg[0] != "":
		return seg[0], true
	}
	return "", false
}
