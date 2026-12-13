//go:build !linux

package bridge

import (
	"errors"
	"io"
)

var errDeviceResourceWatchUnsupported = errors.New("Android resource watch currently requires Linux and the watch command")

func checkDeviceResourceWatchSupport() error {
	return errDeviceResourceWatchUnsupported
}

func startDeviceResourceWatch(_, _ string, _ []string) (io.ReadCloser, func(), error) {
	return nil, nil, errDeviceResourceWatchUnsupported
}
