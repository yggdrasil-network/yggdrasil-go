package tun

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSetupFD(t *testing.T) {
	var adapter TunAdapter
	if err := adapter.setupFD(-1, "", 1280); !errors.Is(err, unix.EBADF) {
		t.Fatalf("invalid descriptor: %v", err)
	}

	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("TUN unavailable: %v", err)
	}
	defer func() {
		if fd >= 0 {
			unix.Close(fd)
		}
	}()
	req, err := unix.NewIfreq("")
	if err != nil {
		t.Fatal(err)
	}
	req.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, req); err != nil {
		if errors.Is(err, unix.EPERM) {
			t.Skip("creating a test TUN requires CAP_NET_ADMIN")
		}
		t.Fatal(err)
	}
	if err := adapter.setupFD(int32(fd), "", 1280); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adapter.Stop(); err != nil {
			t.Errorf("stop TUN adapter: %v", err)
		}
	})
	if err := unix.Close(fd); err != nil {
		t.Fatal(err)
	}
	fd = -1
	if adapter.MTU() != 1280 {
		t.Fatalf("unexpected MTU: %d", adapter.MTU())
	}
	conn, err := adapter.iface.File().SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Control(func(raw uintptr) {
		flags, err := unix.FcntlInt(raw, unix.F_GETFL, 0)
		if err != nil || flags&unix.O_NONBLOCK == 0 {
			t.Errorf("expected a live nonblocking descriptor, flags=%x err=%v", flags, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}
