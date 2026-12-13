//go:build linux

package bridge

import (
	"bufio"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDeviceWatchRunsLiteralWatchInPTY(t *testing.T) {
	if err := checkDeviceResourceWatchSupport(); err != nil {
		t.Skip(err)
	}
	adbStub := filepath.Join(t.TempDir(), "adb-stub")
	content := "#!/bin/sh\nprintf '%s\\n' 'AGS_RESOURCE|MemTotal:=4194304,MemAvailable:=3145728,SwapTotal:=0,SwapFree:=0,|none'\n"
	if err := os.WriteFile(adbStub, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	reader, stop, err := startDeviceResourceWatch(adbStub, "device-1", os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	lines := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 1024), 64*1024)
		scanner.Split(scanWatchRecord)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()
	select {
	case line := <-lines:
		snapshot, ok := parseDeviceResourceLine(line)
		if !ok || snapshot.RAM == nil || snapshot.RAM.TotalBytes != 4<<30 {
			t.Fatalf("watch PTY output was not parsed as guest metrics: %q, %+v", line, snapshot)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch did not emit a guest resource line through its PTY")
	}
}
