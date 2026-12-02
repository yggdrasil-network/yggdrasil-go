//go:build linux

package core

import (
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// WARNING: This context is used both by net.Dialer and net.Listen in tcp.go

func (t *linkTCP) tcpContext(network, address string, c syscall.RawConn) error {
	return nil
}

func (t *linkTCP) getControl(sintf string) func(string, string, syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		var bindErr error
		if err := c.Control(func(fd uintptr) {
			bindErr = unix.BindToDevice(int(fd), sintf)
		}); err != nil {
			return fmt.Errorf("access socket for source interface %q: %w", sintf, err)
		}
		if bindErr != nil {
			return fmt.Errorf("bind to source interface %q: %w", sintf, bindErr)
		}
		return t.tcpContext(network, address, c)
	}
}
