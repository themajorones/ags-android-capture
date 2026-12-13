package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"nhooyr.io/websocket"
)

const deviceResourceInterval = time.Second
const deviceResourceStaleAfter = 3 * time.Second

type byteMetric struct {
	UsedBytes  uint64 `json:"usedBytes"`
	TotalBytes uint64 `json:"totalBytes"`
}

type deviceResourceSnapshot struct {
	Kind       string      `json:"kind"`
	SampledAt  *time.Time  `json:"sampledAt"`
	IntervalMs int         `json:"intervalMs"`
	RAM        *byteMetric `json:"ram"`
	ZRAM       *byteMetric `json:"zram"`
	Swap       *byteMetric `json:"swap"`
}

func emptyDeviceResourceSnapshot() deviceResourceSnapshot {
	return deviceResourceSnapshot{
		Kind:       "device-resources",
		IntervalMs: int(deviceResourceInterval / time.Millisecond),
	}
}

func (s *Server) WatchDeviceResources(w http.ResponseWriter, r *http.Request) {
	if !s.originAllowed(r.Header.Get("Origin")) {
		http.Error(w, "browser origin is not allowed", http.StatusForbidden)
		return
	}
	serial := strings.TrimSpace(r.URL.Query().Get("serial"))
	if !validSerial(serial) {
		http.Error(w, "serial must be an ADB device id or host:port", http.StatusBadRequest)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "device resource watch closed")
	conn.SetReadLimit(1024)
	finishWatch := s.beginResourceWatch()
	defer finishWatch()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if err := checkDeviceResourceWatchSupport(); err != nil {
		_ = writeWatchError(ctx, conn, "watch_unsupported", err.Error())
		return
	}
	// Game View may pass the configured host alias (for example devnode:5555),
	// while this machine's ADB server only knows the resolved device address.
	// Use the same resolution/connect path as scrcpy so monitoring follows the
	// device across helper restarts and does not depend on a prior preview.
	adbEnv, resolvedSerial, err := s.resolveResourceDevice(ctx, serial)
	if err != nil {
		_ = writeWatchError(ctx, conn, "device_unavailable", err.Error())
		return
	}
	reader, stop, err := s.startDeviceResourceWatch(s.config.ADBPath, resolvedSerial, adbEnv)
	if err != nil {
		_ = writeWatchError(ctx, conn, "watch_start_failed", err.Error())
		return
	}
	defer stop()

	samples := make(chan deviceResourceSnapshot, 1)
	readDone := make(chan error, 1)
	go func() {
		defer close(samples)
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 1024), 64*1024)
		scanner.Split(scanWatchRecord)
		for scanner.Scan() {
			snapshot, ok := parseDeviceResourceLine(scanner.Text())
			if !ok {
				continue
			}
			select {
			case samples <- snapshot:
			default:
				select {
				case <-samples:
				default:
				}
				samples <- snapshot
			}
		}
		if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
			readDone <- err
			return
		}
		readDone <- io.EOF
	}()

	clientDone := make(chan error, 1)
	go func() {
		for {
			_, _, readErr := conn.Read(ctx)
			if readErr != nil {
				clientDone <- readErr
				return
			}
		}
	}()

	latest := emptyDeviceResourceSnapshot()
	if err := writeDeviceResourceSnapshot(ctx, conn, latest); err != nil {
		return
	}
	ticker := time.NewTicker(deviceResourceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-clientDone:
			return
		case <-readDone:
			return
		case sample, ok := <-samples:
			if !ok {
				return
			}
			latest = sample
		case now := <-ticker.C:
			if latest.SampledAt == nil || now.Sub(*latest.SampledAt) > deviceResourceStaleAfter {
				latest = emptyDeviceResourceSnapshot()
			}
			if err := writeDeviceResourceSnapshot(ctx, conn, latest); err != nil {
				return
			}
		}
	}
}

func scanWatchRecord(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if index := bytes.IndexAny(data, "\r\n"); index >= 0 {
		return index + 1, data[:index], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func writeDeviceResourceSnapshot(ctx context.Context, conn *websocket.Conn, snapshot deviceResourceSnapshot) error {
	data, err := json.Marshal(snapshot)
	if err != nil {
		return fmt.Errorf("encode Android resource snapshot: %w", err)
	}
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, data)
}

func writeWatchError(ctx context.Context, conn *websocket.Conn, code, message string) error {
	data, err := json.Marshal(map[string]string{"kind": "error", "code": code, "message": message})
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, data)
}

// Keep one concurrent read active so WebSocket close and ping frames are
// processed while the server streams its one-second resource snapshots.

// parseDeviceResourceLine accepts the single-line output emitted by the guest
// shell command under watch. Terminal control sequences are stripped because
// watch is intentionally run inside a PTY.
func parseDeviceResourceLine(raw string) (deviceResourceSnapshot, bool) {
	line := stripTerminalControls(raw)
	marker := strings.LastIndex(line, "AGS_RESOURCE|")
	if marker < 0 {
		return deviceResourceSnapshot{}, false
	}
	parts := strings.SplitN(line[marker+len("AGS_RESOURCE|"):], "|", 2)
	if len(parts) != 2 {
		return deviceResourceSnapshot{}, false
	}
	meminfo := make(map[string]uint64)
	for _, field := range strings.Split(parts[0], ",") {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		parsed, ok := parseUint(value)
		if ok {
			meminfo[strings.TrimSuffix(key, ":")] = parsed
		}
	}

	now := time.Now().UTC()
	snapshot := emptyDeviceResourceSnapshot()
	snapshot.SampledAt = &now
	if totalKB, hasTotal := meminfo["MemTotal"]; hasTotal {
		if availableKB, hasAvailable := meminfo["MemAvailable"]; hasAvailable && availableKB <= totalKB {
			snapshot.RAM = &byteMetric{
				UsedBytes:  (totalKB - availableKB) * 1024,
				TotalBytes: totalKB * 1024,
			}
		}
	}
	if totalKB, hasTotal := meminfo["SwapTotal"]; hasTotal && totalKB > 0 {
		if freeKB, hasFree := meminfo["SwapFree"]; hasFree && freeKB <= totalKB {
			snapshot.Swap = &byteMetric{
				UsedBytes:  (totalKB - freeKB) * 1024,
				TotalBytes: totalKB * 1024,
			}
		}
	}

	var zramUsedBytes, zramTotalBytes uint64
	redroid := false
	deviceEntries := strings.Split(parts[1], ";")
	for _, entry := range deviceEntries {
		deviceFields := strings.SplitN(entry, ":", 2)
		if len(deviceFields) == 2 && deviceFields[0] == "redroid" && deviceFields[1] == "1" {
			redroid = true
		}
	}
	for _, entry := range deviceEntries {
		if redroid {
			break
		}
		deviceFields := strings.SplitN(entry, ":", 2)
		if len(deviceFields) != 2 || !strings.HasPrefix(deviceFields[0], "zram") {
			continue
		}
		mmStats := strings.Fields(deviceFields[1])
		if len(mmStats) < 4 {
			continue
		}
		usedBytes, usedOK := parseUint(mmStats[0])
		totalBytes, totalOK := parseUint(mmStats[3])
		if !usedOK || !totalOK || totalBytes == 0 || usedBytes > totalBytes {
			continue
		}
		zramUsedBytes += usedBytes
		zramTotalBytes += totalBytes
	}
	if zramTotalBytes > 0 {
		snapshot.ZRAM = &byteMetric{UsedBytes: zramUsedBytes, TotalBytes: zramTotalBytes}
	}
	return snapshot, snapshot.RAM != nil || snapshot.Swap != nil || snapshot.ZRAM != nil
}

func parseUint(value string) (uint64, bool) {
	var parsed uint64
	if value == "" {
		return 0, false
	}
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return 0, false
		}
		parsed = parsed*10 + uint64(digit-'0')
	}
	return parsed, true
}

func stripTerminalControls(value string) string {
	var output strings.Builder
	for index := 0; index < len(value); {
		current := value[index]
		if current == '\x1b' && index+1 < len(value) && value[index+1] == '[' {
			index += 2
			for index < len(value) {
				code := value[index]
				index++
				if code >= 0x40 && code <= 0x7e {
					break
				}
			}
			continue
		}
		if current == '\r' {
			index++
			continue
		}
		if current >= 0x20 || current == '\t' {
			output.WriteByte(current)
		}
		index++
	}
	return output.String()
}
