//go:build unix

package p2p

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParsePrivateKeyRejectsFIFOWithoutBlocking(t *testing.T) {
	file := filepath.Join(t.TempDir(), "nodekey")
	if err := syscall.Mkfifo(file, 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := ParsePrivateKey(file, "")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "is a named pipe") {
			t.Fatalf("expected a named-pipe error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ParsePrivateKey blocked on a FIFO")
	}
}
