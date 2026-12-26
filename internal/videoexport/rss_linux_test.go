package videoexport

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

// A process that exits after its record was opened, before it is read, counts as
// zero: Chromium's helpers come and go while a render is watched.
func TestObserveRSSProcessExitsDuringRead(t *testing.T) {
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	statm, err := os.Open(fmt.Sprintf("/proc/%d/statm", child.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer statm.Close()
	_ = child.Process.Kill()
	_ = child.Wait()
	var vanished error
	read := func(pid int) (int64, error) {
		if pid == child.Process.Pid {
			var rss int64
			rss, vanished = readRSS(statm)
			return rss, vanished
		}
		return processRSS(pid)
	}
	var peak int64
	if err := observeRSS([]int{child.Process.Pid, os.Getpid()}, read, &peak); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(vanished, syscall.ESRCH) || peak <= 0 {
		t.Fatalf("read of the exited process: %v; peak %d", vanished, peak)
	}
	// Gone before its record is opened.
	if err := observeRSS([]int{child.Process.Pid}, processRSS, new(int64)); err != nil {
		t.Fatal(err)
	}
}

func TestObserveRSSErrorsAndBudget(t *testing.T) {
	denied := &os.PathError{Op: "read", Path: "/proc/1/statm", Err: syscall.EACCES}
	malformed := errors.New("invalid video memory accounting")
	for name, c := range map[string]struct {
		sizes []int64 // by PID; -1 has exited
		err   error   // of the PID after them
		want  string
		peak  int64
	}{
		"sum":                     {[]int64{3, -1, 4}, nil, "", 7},
		"at the budget":           {[]int64{MaxRSSBytes, -1}, nil, "", MaxRSSBytes},
		"over the budget":         {[]int64{MaxRSSBytes, -1, 1}, nil, "budget exceeded", MaxRSSBytes + 1},
		"unreadable":              {[]int64{3}, denied, "permission denied", 1},
		"malformed":               {[]int64{-1}, malformed, malformed.Error(), 1},
		"all gone keeps the peak": {[]int64{-1, -1}, nil, "", 1},
	} {
		var pids []int
		for pid := range c.sizes {
			pids = append(pids, pid)
		}
		if c.err != nil {
			pids = append(pids, len(c.sizes))
		}
		peak := int64(1)
		err := observeRSS(pids, func(pid int) (int64, error) {
			if pid == len(c.sizes) {
				return 0, c.err
			}
			if c.sizes[pid] < 0 {
				return 0, &os.PathError{Op: "read", Path: "/proc/2/statm", Err: syscall.ESRCH}
			}
			return c.sizes[pid], nil
		}, &peak)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) || peak != c.peak {
			t.Errorf("%s: %v, peak %d; want %q, peak %d", name, err, peak, c.want, c.peak)
		}
	}
	if _, err := readRSS(strings.NewReader("1")); err == nil {
		t.Error("a short record was accepted")
	}
}
