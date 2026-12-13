//go:build linux

package bridge

import (
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/creack/pty"
)

// AGS overlays only zram0/mm_stat with container-scoped cgroup values. Do not
// enumerate other host-visible zram devices from the guest sysfs tree.
const guestResourceShellScript = `printf 'AGS_RESOURCE|'; awk '/^(MemTotal|MemAvailable|SwapTotal|SwapFree):/ { printf "%s=%s,", $1, $2 }' /proc/meminfo; printf '|'; d=/sys/block/zram0; if [ -r "$d/mm_stat" ]; then stats="$(cat "$d/mm_stat" 2>/dev/null)"; [ -z "$stats" ] || printf 'zram0:%s;' "$stats"; fi; printf '\n'`

func checkDeviceResourceWatchSupport() error {
	if _, err := exec.LookPath("watch"); err != nil {
		return fmt.Errorf("Android resource watch requires the Linux watch command")
	}
	return nil
}

func startDeviceResourceWatch(adbPath, serial string, environment []string) (io.ReadCloser, func(), error) {
	watchPath, err := exec.LookPath("watch")
	if err != nil {
		return nil, nil, fmt.Errorf("Android resource watch requires the Linux watch command")
	}
	if strings.TrimSpace(adbPath) == "" {
		return nil, nil, fmt.Errorf("system ADB is not configured")
	}
	command := exec.Command(watchPath,
		"--interval", "1",
		"--precise",
		"--follow",
		"--no-title",
		"--no-wrap",
		"--exec",
		adbPath, "-s", serial, "exec-out", "sh", "-c", guestResourceShellScript,
	)
	command.Env = append(environment, "TERM=xterm", "LC_ALL=C")
	reader, err := pty.StartWithSize(command, &pty.Winsize{Rows: 24, Cols: 4096})
	if err != nil {
		return nil, nil, fmt.Errorf("start Android resource watch: %w", err)
	}
	stop := func() {
		terminateProcessTree(command)
		_ = reader.Close()
		_ = command.Wait()
	}
	return reader, stop, nil
}
