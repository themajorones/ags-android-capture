package bridge

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"nhooyr.io/websocket"
)

type Config struct {
	ADBPath         string
	ScrcpyPath      string
	AllowedOrigins  []string
	ADBOrigins      []string
	IdleTimeout     time.Duration
	SessionWaitTime time.Duration
}

type Server struct {
	config                   Config
	mu                       sync.Mutex
	streams                  map[*streamSession]struct{}
	deviceStream             map[string]*streamSession
	deviceStarts             map[string]*deviceStartGate
	resourceWatches          int
	adbConnections           int
	last                     time.Time
	startDeviceResourceWatch func(adbPath, serial string, env []string) (io.ReadCloser, func(), error)
	resolveResourceDevice    func(ctx context.Context, serial string) ([]string, string, error)
}

// A device has one scrcpy owner at a time. This prevents duplicate browser
// tabs or reconnects from launching competing Android mirror servers, while
// streams for different devices remain independent.
type streamSession struct {
	serial string
	cancel context.CancelFunc
	done   chan struct{}
}

type deviceStartGate struct {
	token chan struct{}
	users int
}

func New(config Config) *Server {
	if config.IdleTimeout == 0 {
		config.IdleTimeout = time.Minute
	}
	if config.SessionWaitTime <= 0 {
		config.SessionWaitTime = 20 * time.Second
	}
	server := &Server{
		config:       config,
		streams:      make(map[*streamSession]struct{}),
		deviceStream: make(map[string]*streamSession),
		deviceStarts: make(map[string]*deviceStartGate),
		last:         time.Now(),
	}
	server.startDeviceResourceWatch = startDeviceResourceWatch
	server.resolveResourceDevice = server.connectDevice
	return server
}

// Serialize only scrcpy startup for a given device. Concurrent startup pushes
// the same server archive path on Android and can make app_process launch a
// partially replaced jar; once the first stream header arrives, both streams
// may run independently.
func (s *Server) acquireDeviceStartup(ctx context.Context, serial string) (func(), error) {
	s.mu.Lock()
	gate := s.deviceStarts[serial]
	if gate == nil {
		gate = &deviceStartGate{token: make(chan struct{}, 1)}
		gate.token <- struct{}{}
		s.deviceStarts[serial] = gate
	}
	gate.users++
	s.mu.Unlock()

	releaseUser := func() {
		s.mu.Lock()
		gate.users--
		if gate.users == 0 && s.deviceStarts[serial] == gate {
			delete(s.deviceStarts, serial)
		}
		s.mu.Unlock()
	}
	select {
	case <-ctx.Done():
		releaseUser()
		return nil, ctx.Err()
	case <-gate.token:
		if err := ctx.Err(); err != nil {
			gate.token <- struct{}{}
			releaseUser()
			return nil, err
		}
		return func() {
			gate.token <- struct{}{}
			releaseUser()
		}, nil
	}
}

func (s *Server) Health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s.mu.Lock()
	streamCount := len(s.streams)
	watchCount := s.resourceWatches
	s.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":             "ok",
		"streamActive":       streamCount > 0,
		"streamCount":        streamCount,
		"resourceWatchCount": watchCount,
		"streamMode":         "local scrcpy packets",
	})
}

func (s *Server) beginResourceWatch() func() {
	s.mu.Lock()
	s.resourceWatches++
	s.last = time.Now()
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.resourceWatches--
		s.last = time.Now()
		s.mu.Unlock()
	}
}

func (s *Server) Stream(w http.ResponseWriter, r *http.Request) {
	s.serveStream(w, r, false)
}

func (s *Server) Preview(w http.ResponseWriter, r *http.Request) {
	s.serveStream(w, r, true)
}

func (s *Server) serveStream(w http.ResponseWriter, r *http.Request, preview bool) {
	origin := r.Header.Get("Origin")
	if !s.originAllowed(origin) {
		http.Error(w, "browser origin is not allowed", http.StatusForbidden)
		return
	}
	request, err := parseStreamRequest(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// The helper intentionally accepts AGS pages from any host. Disable the
		// library's host-only check so machine-specific hostnames work.
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionDisabled,
	})
	if err != nil {
		log.Printf("browser stream handshake rejected: %v", err)
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "stream closed")

	request.preview = preview
	parent := r.Context()
	if preview {
		parent = conn.CloseRead(parent)
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	session := &streamSession{serial: request.serial, cancel: cancel, done: make(chan struct{})}
	s.mu.Lock()
	var previous *streamSession
	if !preview {
		previous = s.deviceStream[request.serial]
		s.deviceStream[request.serial] = session
	}
	s.streams[session] = struct{}{}
	s.last = time.Now()
	activeStreams := len(s.streams)
	s.mu.Unlock()
	log.Printf("browser stream started for %s (active streams: %d)", request.serial, activeStreams)
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.streams, session)
		if s.deviceStream[request.serial] == session {
			delete(s.deviceStream, request.serial)
		}
		s.last = time.Now()
		activeStreams := len(s.streams)
		s.mu.Unlock()
		close(session.done)
		log.Printf("browser stream closed for %s (active streams: %d)", request.serial, activeStreams)
	}()
	if previous != nil {
		log.Printf("replacing existing stream for %s", request.serial)
		previous.cancel()
		select {
		case <-previous.done:
		case <-ctx.Done():
			return
		}
	}
	if ctx.Err() != nil {
		return
	}

	if err := s.runStream(ctx, conn, request); err != nil && ctx.Err() == nil {
		log.Printf("device stream ended: %v", err)
		failure, _ := json.Marshal(map[string]string{"kind": "error", "message": err.Error()})
		_ = writeWebSocket(ctx, conn, websocket.MessageText, failure)
		_ = conn.Close(websocket.StatusInternalError, "device stream failed")
	}
}

func (s *Server) activeStreamCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.streams)
}

func (s *Server) resourceWatchCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resourceWatches
}

func (s *Server) originAllowed(origin string) bool {
	if origin == "" {
		return false
	}
	for _, allowed := range s.config.AllowedOrigins {
		if allowed == "*" || origin == allowed {
			return true
		}
	}
	return false
}

func (s *Server) ExitWhenIdle(ctx context.Context, server *http.Server) {
	if s.config.IdleTimeout < 0 {
		return
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			idle := len(s.streams) == 0 && s.resourceWatches == 0 && s.adbConnections == 0 && time.Since(s.last) >= s.config.IdleTimeout
			s.mu.Unlock()
			if idle {
				log.Print("no local stream requested; stopping the per-user bridge")
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_ = server.Shutdown(shutdownCtx)
				cancel()
				return
			}
		}
	}
}
