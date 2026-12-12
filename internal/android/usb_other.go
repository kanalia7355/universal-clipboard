//go:build !linux

package android

import (
	"errors"
	"io"
)

type usbInterface struct{}

func (*usbInterface) open() (io.ReadWriteCloser, error) {
	return nil, errors.New("USB pairing requires Linux")
}
func usbDevices(string) []device { return nil }
