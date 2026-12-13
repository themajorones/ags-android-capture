package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

func TestParseDeviceResourceLineUsesGuestLimits(t *testing.T) {
	line := "\x1b[H\x1b[2JAGS_RESOURCE|MemTotal:=4194304,MemAvailable:=3145728,SwapTotal:=1048576,SwapFree:=786432,|zram0:268435456 134217728 150000000 536870912 150000000 0 0 0 0;zram1:1048576 500000 700000 10485760 700000 0 0 0 0;"
	snapshot, ok := parseDeviceResourceLine(line)
	if !ok {
		t.Fatal("expected a valid resource line")
	}
	if snapshot.RAM == nil || snapshot.RAM.UsedBytes != 1<<30 || snapshot.RAM.TotalBytes != 4<<30 {
		t.Fatalf("unexpected RAM metric: %+v", snapshot.RAM)
	}
	if snapshot.Swap == nil || snapshot.Swap.UsedBytes != 256<<20 || snapshot.Swap.TotalBytes != 1<<30 {
		t.Fatalf("unexpected swap metric: %+v", snapshot.Swap)
	}
	if snapshot.ZRAM == nil || snapshot.ZRAM.UsedBytes != 269_484_032 || snapshot.ZRAM.TotalBytes != 547_356_672 {
		t.Fatalf("zRAM should use mm_stat original bytes and guest mem_limit: %+v", snapshot.ZRAM)
	}
	if snapshot.SampledAt == nil {
		t.Fatal("valid sample must include sampledAt")
	}
}

func TestParseDeviceResourceLineRepresentsAbsentMetricsAsNull(t *testing.T) {
	snapshot, ok := parseDeviceResourceLine("AGS_RESOURCE|MemTotal:=1024,MemAvailable:=512,SwapTotal:=0,SwapFree:=0,|none")
	if !ok {
		t.Fatal("expected RAM-only sample to be valid")
	}
	if snapshot.RAM == nil || snapshot.ZRAM != nil || snapshot.Swap != nil {
		t.Fatalf("absent metrics should remain nil: %+v", snapshot)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"zram":null`, `"swap":null`} {
		if !strings.Contains(string(encoded), field) {
			t.Fatalf("missing explicit null field %s in %s", field, encoded)
		}
	}
}

func TestParseDeviceResourceLineDoesNotDuplicateRedroidSwapAsZRAM(t *testing.T) {
	snapshot, ok := parseDeviceResourceLine("AGS_RESOURCE|MemTotal:=4194304,MemAvailable:=3145728,SwapTotal:=4194304,SwapFree:=3145728,|redroid:1;zram0:1048576 1048576 1048576 4194304 1048576 0 0 0 0;")
	if !ok {
		t.Fatal("expected valid Redroid resource sample")
	}
	if snapshot.Swap == nil || snapshot.Swap.UsedBytes != 1<<30 || snapshot.ZRAM != nil {
		t.Fatalf("Redroid swap must be reported once, not duplicated as zRAM: %+v", snapshot)
	}
}

func TestParseDeviceResourceLineRejectsMalformedInput(t *testing.T) {
	for _, line := range []string{"", "watch failed", "AGS_RESOURCE|MemTotal:=1|zram0:bad"} {
		if _, ok := parseDeviceResourceLine(line); ok {
			t.Errorf("accepted malformed line %q", line)
		}
	}
}

func TestWatchDeviceResourcesValidatesOriginAndSerial(t *testing.T) {
	server := New(Config{AllowedOrigins: []string{"https://ags.example"}})
	handler := http.HandlerFunc(server.WatchDeviceResources)
	for _, test := range []struct {
		name       string
		url        string
		origin     string
		wantStatus int
	}{
		{name: "missing origin", url: "/v1/device/watch?serial=device-1", wantStatus: http.StatusForbidden},
		{name: "untrusted origin", url: "/v1/device/watch?serial=device-1", origin: "https://evil.example", wantStatus: http.StatusForbidden},
		{name: "invalid serial", url: "/v1/device/watch?serial=bad%3Bcommand", origin: "https://ags.example", wantStatus: http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, test.url, nil)
			if test.origin != "" {
				request.Header.Set("Origin", test.origin)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.Code, test.wantStatus)
			}
		})
	}
}

func TestWatchDeviceResourcesStreamsSamplesWithoutADB(t *testing.T) {
	if err := checkDeviceResourceWatchSupport(); err != nil {
		t.Skip(err)
	}
	reader, writer := io.Pipe()
	server := New(Config{AllowedOrigins: []string{"http://ags.example"}})
	server.resolveResourceDevice = func(_ context.Context, serial string) ([]string, string, error) {
		if serial != "device-1" {
			t.Fatalf("requested serial = %q", serial)
		}
		return nil, serial, nil
	}
	server.startDeviceResourceWatch = func(_ string, serial string, _ []string) (io.ReadCloser, func(), error) {
		if serial != "device-1" {
			t.Fatalf("serial = %q", serial)
		}
		return reader, func() { _ = writer.Close() }, nil
	}
	httpServer := httptest.NewServer(http.HandlerFunc(server.WatchDeviceResources))
	defer httpServer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/v1/device/watch?serial=device-1"
	connection, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{"http://ags.example"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close(websocket.StatusNormalClosure, "test done")

	readSnapshot := func() deviceResourceSnapshot {
		t.Helper()
		_, data, readErr := connection.Read(ctx)
		if readErr != nil {
			t.Fatal(readErr)
		}
		var snapshot deviceResourceSnapshot
		if err := json.Unmarshal(data, &snapshot); err != nil {
			t.Fatalf("decode snapshot %q: %v", data, err)
		}
		return snapshot
	}
	first := readSnapshot()
	if first.Kind != "device-resources" || first.IntervalMs != 1000 || first.RAM != nil {
		t.Fatalf("unexpected initial unavailable snapshot: %+v", first)
	}

	go func() {
		_, _ = io.WriteString(writer, "AGS_RESOURCE|MemTotal:=4194304,MemAvailable:=3145728,SwapTotal:=0,SwapFree:=0,|none\n")
	}()
	sample := readSnapshot()
	if sample.RAM == nil || sample.RAM.TotalBytes != 4<<30 {
		t.Fatalf("websocket did not publish device sample: %+v", sample)
	}
}

func TestWatchDeviceResourcesSendsStartErrorAfterUpgrade(t *testing.T) {
	if err := checkDeviceResourceWatchSupport(); err != nil {
		t.Skip(err)
	}
	server := New(Config{AllowedOrigins: []string{"http://ags.example"}})
	server.resolveResourceDevice = func(_ context.Context, serial string) ([]string, string, error) {
		return nil, serial, nil
	}
	server.startDeviceResourceWatch = func(string, string, []string) (io.ReadCloser, func(), error) {
		return nil, nil, errors.New("system ADB is unavailable")
	}
	httpServer := httptest.NewServer(http.HandlerFunc(server.WatchDeviceResources))
	defer httpServer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/v1/device/watch?serial=device-1"
	connection, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{"http://ags.example"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close(websocket.StatusNormalClosure, "test done")
	_, data, err := connection.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var response map[string]string
	if err := json.Unmarshal(data, &response); err != nil {
		t.Fatalf("decode watch error %q: %v", data, err)
	}
	if response["kind"] != "error" || response["code"] != "watch_start_failed" {
		t.Fatalf("unexpected watch start error: %s", data)
	}
}
