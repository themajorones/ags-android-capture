package bridge

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"time"

	"nhooyr.io/websocket"
)

const maxADBConnections = 16

// ADB relays the ADB server protocol, including streaming shell and sync
// services. The frontend speaks ADB and chooses the service and transport.
func (s *Server) ADB(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if !trustedADBOrigin(origin) || !slices.Contains(s.config.ADBOrigins, origin) {
		http.Error(w, "ADB origin is not allowed", http.StatusForbidden)
		return
	}

	s.mu.Lock()
	if s.adbConnections >= maxADBConnections {
		s.mu.Unlock()
		http.Error(w, "too many ADB connections", http.StatusServiceUnavailable)
		return
	}
	s.adbConnections++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.adbConnections--
		s.last = time.Now()
		s.mu.Unlock()
	}()

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// The exact origin check above owns authorization.
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	adb, err := dialADB(ctx, s.config.ADBPath)
	cancel()
	if err != nil {
		log.Printf("local ADB transport unavailable: %v", err)
		_ = conn.Close(websocket.StatusInternalError, "local ADB server is unavailable")
		return
	}
	defer adb.Close()

	stream := websocket.NetConn(r.Context(), conn, websocket.MessageBinary)
	defer stream.Close()

	// Both halves must terminate when the browser disconnects. Closing ADB
	// here releases the current transport or streaming shell on the server.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(adb, stream)
		_ = adb.Close()
	}()
	_, _ = io.Copy(stream, adb)
	_ = conn.CloseNow()
	<-done
}

func dialADB(ctx context.Context, path string) (net.Conn, error) {
	var dialer net.Dialer
	const address = "127.0.0.1:5037"
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err == nil {
		return conn, nil
	}
	if _, err := runADB(ctx, path, adbEnvironment(path, os.Environ()), "start-server"); err != nil {
		return nil, err
	}
	return dialer.DialContext(ctx, "tcp", address)
}

func trustedADBOrigin(origin string) bool {
	value, err := url.Parse(origin)
	if err != nil || value.Hostname() == "" || value.User != nil || value.Path != "" || value.RawQuery != "" || value.Fragment != "" {
		return false
	}
	if value.Scheme == "https" {
		return true
	}
	ip := net.ParseIP(value.Hostname())
	return value.Scheme == "http" && (value.Hostname() == "localhost" || ip.IsLoopback())
}
