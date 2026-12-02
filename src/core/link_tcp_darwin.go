//go:build darwin

package core

import (
	"fmt"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// WARNING: This context is used both by net.Dialer and net.Listen in tcp.go

func (t *linkTCP) tcpContext(network, address string, c syscall.RawConn) error {
	var control error
	var recvanyif error

	control = c.Control(func(fd uintptr) {
		// sys/socket.h: #define	SO_RECV_ANYIF	0x1104
		recvanyif = unix.SetsockoptInt(int(fd), syscall.SOL_SOCKET, 0x1104, 1)
	})

	switch {
	case recvanyif != nil:
		return recvanyif
	default:
		return control
	}
}

func (t *linkTCP) getControl(sintf string) func(string, string, syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		iface, err := net.InterfaceByName(sintf)
		if err != nil {
			return fmt.Errorf("look up source interface %q: %w", sintf, err)
		}

		var level, option int
		switch network {
		case "tcp4":
			level, option = unix.IPPROTO_IP, unix.IP_BOUND_IF
		case "tcp6":
			level, option = unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF
		default:
			return fmt.Errorf("bind to source interface %q: unsupported network %q", sintf, network)
		}

		var bindErr error
		if err := c.Control(func(fd uintptr) {
			bindErr = unix.SetsockoptInt(int(fd), level, option, iface.Index)
		}); err != nil {
			return fmt.Errorf("access socket for source interface %q: %w", sintf, err)
		}
		if bindErr != nil {
			return fmt.Errorf("bind to source interface %q: %w", sintf, bindErr)
		}
		return t.tcpContext(network, address, c)
	}
}
