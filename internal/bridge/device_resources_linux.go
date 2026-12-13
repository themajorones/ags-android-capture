//go:build linux

package bridge

import (
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/creack/pty"
)

// Redroid's AGS image derives zram mm_stat from cgroup swap counters. It is the
// same usage as /proc/meminfo SwapUsed, so do not report it as a second metric.
// Other Android devices can still report their own zram0 statistics.
const guestResourceShellScript = `printf 'AGS_RESOURCE|'; awk '/^(MemTotal|MemAvailable|SwapTotal|SwapFree):/ { printf "%s=%s,", $1, $2 }' /proc/meminfo; printf '|'; case "$(getprop ro.product.model 2>/dev/null)" in redroid*) printf 'redroid:1;' ;; *) d=/sys/block/zram0; if [ -r "$d/mm_stat" ]; then stats="$(cat "$d/mm_stat" 2>/dev/null)"; [ -z "$stats" ] || printf 'zram0:%s;' "$stats"; fi ;; esac; printf '\n'`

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
