package darwinproc

import (
	"net"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Descriptors that close during a scan (viewers leaving a recorder) make single
// scans fail, but never hide the process's one loopback listener.
func TestListenerWhileDescriptorsClose(t *testing.T) {
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	want := uint16(l.Addr().(*net.TCPAddr).Port)
	_, generation, e := Listener(os.Getpid())
	if e != nil {
		t.Fatal(e)
	}
	stop := make(chan struct{})
	var churn sync.WaitGroup
	churn.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			fd, e := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
			if e != nil {
				t.Error(e)
				return
			}
			time.Sleep(time.Millisecond)
			_ = unix.Close(fd)
		}
	})
	defer churn.Wait()
	defer close(stop)
	failed, scans := 0, 0
	for deadline := time.Now().Add(30 * time.Second); failed < 5; scans++ {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d scans met a closed descriptor", failed, scans)
		}
		switch _, _, e := scanListener(os.Getpid()); e {
		case nil:
		case syscall.EBADF:
			failed++
		default:
			t.Fatalf("scan %d: %v", scans, e)
		}
		if port, now, e := Listener(os.Getpid()); e != nil || port != want || now != generation {
			t.Fatalf("listener %d/%d, want %d/%d: %v", port, now, want, generation, e)
		}
	}
	if e := l.Close(); e != nil {
		t.Fatal(e)
	}
	if port, _, e := Listener(os.Getpid()); e == nil {
		t.Fatal("a closed listener was found", port)
	}
}
