//go:build !linux && !windows

package android

import (
	"errors"
	"io"
	"syscall"
)

var errRefused error = syscall.ECONNREFUSED

type usbInterface struct{}

func (*usbInterface) open() (io.ReadWriteCloser, error) {
	return nil, errors.New("USB pairing requires Linux or Windows")
}
func usbDevices(string) []device { return nil }
