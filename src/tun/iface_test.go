package tun

import (
	"io"
	"testing"
	"time"

	"github.com/gologme/log"
)

type closedReader struct{ ReadWriteCloser }

func (closedReader) Read([]byte) (int, error) { return 0, io.EOF }

func TestWriterExitsOnCoreShutdown(t *testing.T) {
	adapter := &TunAdapter{ch: make(chan []byte, 1), rwc: closedReader{}, log: log.New(io.Discard, "", 0)}
	done := make(chan struct{})
	go func() {
		adapter.write()
		close(done)
	}()
	adapter.queue()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("writer blocked after core shutdown")
	}
}
