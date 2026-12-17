package core

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/gologme/log"
	"github.com/yggdrasil-network/yggdrasil-go/src/config"
)

// GetLoggerWithPrefix creates a new logger instance with prefix.
// If verbose is set to true, three log levels are enabled: "info", "warn", "error".
func GetLoggerWithPrefix(prefix string, verbose bool) *log.Logger {
	l := log.New(os.Stderr, prefix, log.Flags())
	if !verbose {
		return l
	}
	l.EnableLevel("info")
	l.EnableLevel("warn")
	l.EnableLevel("error")
	return l
}

func require_NoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func require_Error(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error")
	}
}

func require_Equal[T comparable](t *testing.T, a, b T) {
	t.Helper()
	if a != b {
		t.Fatalf("%v != %v", a, b)
	}
}

func require_True(t *testing.T, a bool) {
	t.Helper()
	if !a {
		t.Fatal("expected true")
	}
}

// CreateAndConnectTwo creates two nodes. nodeB connects to nodeA.
// Verbosity flag is passed to logger.
func CreateAndConnectTwo(t testing.TB, verbose bool) (nodeA *Core, nodeB *Core) {
	var err error

	cfgA, cfgB := config.GenerateConfig(), config.GenerateConfig()
	if err = cfgA.GenerateSelfSignedCertificate(); err != nil {
		t.Fatal(err)
	}
	if err = cfgB.GenerateSelfSignedCertificate(); err != nil {
		t.Fatal(err)
	}

	logger := GetLoggerWithPrefix("", false)
	logger.EnableLevel("debug")

	if nodeA, err = New(cfgA.Certificate, logger); err != nil {
		t.Fatal(err)
	}
	if nodeB, err = New(cfgB.Certificate, logger); err != nil {
		t.Fatal(err)
	}

	nodeAListenURL, err := url.Parse("tcp://localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	nodeAListener, err := nodeA.Listen(nodeAListenURL, "")
	if err != nil {
		t.Fatal(err)
	}
	nodeAURL, err := url.Parse("tcp://" + nodeAListener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err = nodeB.CallPeer(nodeAURL, ""); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)

	if l := len(nodeA.GetPeers()); l != 1 {
		t.Fatal("unexpected number of peers", l)
	}
	if l := len(nodeB.GetPeers()); l != 1 {
		t.Fatal("unexpected number of peers", l)
	}

	return nodeA, nodeB
}

// WaitConnected blocks until either nodes negotiated DHT or 5 seconds passed.
func WaitConnected(nodeA, nodeB *Core) bool {
	// It may take up to 3 seconds, but let's wait 5.
	for range 50 {
		time.Sleep(100 * time.Millisecond)
		/*
			if len(nodeA.GetPeers()) > 0 && len(nodeB.GetPeers()) > 0 {
				return true
			}
		*/
		if len(nodeA.GetTree()) > 1 && len(nodeB.GetTree()) > 1 {
			time.Sleep(3 * time.Second) // FIXME hack, there's still stuff happening internally
			return true
		}
	}
	return false
}

// CreateEchoListener creates a routine listening on nodeA. It expects repeats messages of length bufLen.
// It returns a channel used to synchronize the routine with caller.
func CreateEchoListener(t testing.TB, nodeA *Core, bufLen int, repeats int) chan struct{} {
	// Start routine
	done := make(chan struct{})
	go func() {
		buf := make([]byte, bufLen)
		res := make([]byte, bufLen)
		for range repeats {
			n, from, err := nodeA.ReadFrom(buf)
			if err != nil {
				t.Error(err)
				return
			}
			if n != bufLen {
				t.Error("missing data")
				return
			}
			copy(res, buf)
			copy(res[8:24], buf[24:40])
			copy(res[24:40], buf[8:24])
			_, err = nodeA.WriteTo(res, from)
			if err != nil {
				t.Error(err)
			}
		}
		done <- struct{}{}
	}()

	return done
}

// TestCore_Start_Connect checks if two nodes can connect together.
func TestCore_Start_Connect(t *testing.T) {
	CreateAndConnectTwo(t, true)
}

// TestCore_Start_Transfer checks that messages can be passed between nodes (in both directions).
func TestCore_Start_Transfer(t *testing.T) {
	nodeA, nodeB := CreateAndConnectTwo(t, true)
	defer nodeA.Stop()
	defer nodeB.Stop()

	msgLen := 1500
	done := CreateEchoListener(t, nodeA, msgLen, 1)

	if !WaitConnected(nodeA, nodeB) {
		t.Fatal("nodes did not connect")
	}

	// Send
	msg := make([]byte, msgLen)
	_, _ = rand.Read(msg[40:])
	msg[0] = 0x60
	copy(msg[8:24], nodeB.Address())
	copy(msg[24:40], nodeA.Address())
	_, err := nodeB.WriteTo(msg, nodeA.LocalAddr())
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, msgLen)
	_, _, err = nodeB.ReadFrom(buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(msg[40:], buf[40:]) {
		t.Fatal("expected echo")
	}
	<-done
}

// BenchmarkCore_Start_Transfer estimates the possible transfer between nodes (in MB/s).
func BenchmarkCore_Start_Transfer(b *testing.B) {
	nodeA, nodeB := CreateAndConnectTwo(b, false)

	msgLen := 1500 // typical MTU
	done := CreateEchoListener(b, nodeA, msgLen, b.N)

	if !WaitConnected(nodeA, nodeB) {
		b.Fatal("nodes did not connect")
	}

	// Send
	msg := make([]byte, msgLen)
	_, _ = rand.Read(msg[40:])
	msg[0] = 0x60
	copy(msg[8:24], nodeB.Address())
	copy(msg[24:40], nodeA.Address())

	buf := make([]byte, msgLen)

	b.SetBytes(int64(msgLen))
	b.ResetTimer()

	addr := nodeA.LocalAddr()
	for i := 0; i < b.N; i++ {
		_, err := nodeB.WriteTo(msg, addr)
		if err != nil {
			b.Fatal(err)
		}
		_, _, err = nodeB.ReadFrom(buf)
		if err != nil {
			b.Fatal(err)
		}
	}
	<-done
}

func TestAllowedPublicKeys(t *testing.T) {
	logger := GetLoggerWithPrefix("", false)
	cfgA, cfgB := config.GenerateConfig(), config.GenerateConfig()
	require_NoError(t, cfgA.GenerateSelfSignedCertificate())
	require_NoError(t, cfgB.GenerateSelfSignedCertificate())

	nodeA, err := New(cfgA.Certificate, logger, AllowedPublicKey("abcdef"))
	require_NoError(t, err)
	defer nodeA.Stop()

	nodeB, err := New(cfgB.Certificate, logger)
	require_NoError(t, err)
	defer nodeB.Stop()

	u, err := url.Parse("tcp://localhost:0")
	require_NoError(t, err)

	l, err := nodeA.Listen(u, "")
	require_NoError(t, err)

	u, err = url.Parse("tcp://" + l.Addr().String())
	require_NoError(t, err)

	require_NoError(t, nodeB.AddPeer(u, ""))

	time.Sleep(time.Second)

	peers := nodeB.GetPeers()
	require_Equal(t, len(peers), 1)
	require_True(t, !peers[0].Up)
	require_True(t, peers[0].LastError != nil)
}

func TestAllowedPublicKeysLocal(t *testing.T) {
	logger := GetLoggerWithPrefix("", false)
	cfgA, cfgB := config.GenerateConfig(), config.GenerateConfig()
	require_NoError(t, cfgA.GenerateSelfSignedCertificate())
	require_NoError(t, cfgB.GenerateSelfSignedCertificate())

	nodeA, err := New(cfgA.Certificate, logger, AllowedPublicKey("abcdef"))
	require_NoError(t, err)
	defer nodeA.Stop()

	nodeB, err := New(cfgB.Certificate, logger)
	require_NoError(t, err)
	defer nodeB.Stop()

	u, err := url.Parse("tcp://localhost:0")
	require_NoError(t, err)

	l, err := nodeA.ListenLocal(u, "")
	require_NoError(t, err)

	u, err = url.Parse("tcp://" + l.Addr().String())
	require_NoError(t, err)

	require_NoError(t, nodeB.AddPeer(u, ""))

	time.Sleep(time.Second)

	peers := nodeB.GetPeers()
	require_Equal(t, len(peers), 1)
	require_True(t, peers[0].Up)
	require_True(t, peers[0].LastError == nil)
}

func TestGroupPassword(t *testing.T) {
	logger := GetLoggerWithPrefix("", false)
	cfgA, cfgB, cfgC := config.GenerateConfig(), config.GenerateConfig(), config.GenerateConfig()
	require_NoError(t, cfgA.GenerateSelfSignedCertificate())
	require_NoError(t, cfgB.GenerateSelfSignedCertificate())
	require_NoError(t, cfgC.GenerateSelfSignedCertificate())

	nodeA, err := New(cfgA.Certificate, logger, GroupPassword("test-group-password"))
	require_NoError(t, err)
	defer nodeA.Stop()

	nodeB, err := New(cfgB.Certificate, logger, GroupPassword("test-group-password"))
	require_NoError(t, err)
	defer nodeB.Stop()

	nodeC, err := New(cfgC.Certificate, logger, GroupPassword("different-test-group-password"))
	require_NoError(t, err)
	defer nodeC.Stop()

	pathFound := map[string]chan struct{}{
		nodeB.LocalAddr().String(): make(chan struct{}, 1),
		nodeC.LocalAddr().String(): make(chan struct{}, 1),
	}
	nodeA.SetPathNotify(func(key ed25519.PublicKey) {
		pathFound[hex.EncodeToString(key)] <- struct{}{}
	})

	u, err := url.Parse("tcp://localhost:0")
	require_NoError(t, err)

	l, err := nodeA.Listen(u, "")
	require_NoError(t, err)

	u, err = url.Parse("tcp://" + l.Addr().String())
	require_NoError(t, err)

	require_NoError(t, nodeB.AddPeer(u, ""))
	require_NoError(t, nodeC.AddPeer(u, ""))

	require_True(t, WaitConnected(nodeA, nodeB))
	require_True(t, WaitConnected(nodeA, nodeC))

	var connA net.PacketConn = nodeA.PacketConn
	var connB net.PacketConn = nodeB.PacketConn
	var connC net.PacketConn = nodeC.PacketConn

	go func() {
		var buf [1024]byte
		for t.Context().Err() == nil {
			// Needed as encrypted package relies on ReadFrom to process session acks.
			_, _, _ = connA.ReadFrom(buf[:])
		}
	}()

	matchingPasswordMessage := []byte("matching group password")
	differentPasswordMessage := []byte("different group password")

	_, err = connA.WriteTo(matchingPasswordMessage, connB.LocalAddr())
	require_NoError(t, err)

	_, err = connA.WriteTo(differentPasswordMessage, connC.LocalAddr())
	require_NoError(t, err)

	<-pathFound[nodeB.LocalAddr().String()]
	<-pathFound[nodeC.LocalAddr().String()]

	var buf [1024]byte
	deadline := time.Now().Add(3 * time.Second)
	require_NoError(t, connB.SetReadDeadline(deadline))
	require_NoError(t, connC.SetReadDeadline(deadline))

	n, from, err := connB.ReadFrom(buf[:])
	require_NoError(t, err)
	require_Equal(t, from.String(), connA.LocalAddr().String())
	require_True(t, bytes.Equal(buf[:n], matchingPasswordMessage))

	_, _, err = connC.ReadFrom(buf[:])
	require_Error(t, err)
}

func TestPeerCountCallback(t *testing.T) {
	newNode := func() *Core {
		cfg := config.GenerateConfig()
		if err := cfg.GenerateSelfSignedCertificate(); err != nil {
			t.Fatal(err)
		}
		node, err := New(cfg.Certificate, GetLoggerWithPrefix("", false))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(node.Stop)
		return node
	}
	a, b := newNode(), newNode()
	inbound, outbound := make(chan int, 4), make(chan int, 4)
	expect := func(counts <-chan int, want int) {
		t.Helper()
		select {
		case got := <-counts:
			if got != want {
				t.Fatalf("got %d connected peers, want %d", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %d connected peers", want)
		}
	}
	a.SetPeersCallback(func(n int) { inbound <- n })
	b.SetPeersCallback(func(n int) { outbound <- n })
	expect(inbound, 0)
	expect(outbound, 0)
	listener, err := a.Listen(&url.URL{Scheme: "tcp", Host: "127.0.0.1:0"}, "")
	if err != nil {
		t.Fatal(err)
	}
	peer := &url.URL{Scheme: "tcp", Host: listener.Addr().String()}
	if err := b.CallPeer(peer, ""); err != nil {
		t.Fatal(err)
	}
	expect(inbound, 1)
	expect(outbound, 1)
	b.SetPeersCallback(func(n int) { outbound <- n })
	expect(outbound, 1)
	if err := b.RemovePeer(peer, ""); err != nil {
		t.Fatal(err)
	}
	expect(outbound, 0)
	expect(inbound, 0)
}
