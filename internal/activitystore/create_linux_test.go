package activitystore

import (
	"bytes"
	"syscall"
	"testing"
)

// TestCreateWritesNoRollbackJournal guards the cost of a recording start: each
// rollback journal on disk is four more syncs, one after the other.
func TestCreateWritesNoRollbackJournal(t *testing.T) {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		t.Skip(err)
	}
	defer syscall.Close(fd)
	dir := storeDir(t)
	s, err := createStore(dir, identity(), func(point string) error {
		if point == "create-directory" {
			_, err := syscall.InotifyAddWatch(fd, dir, syscall.IN_CREATE)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := make([]byte, 64<<10)
	n, err := syscall.Read(fd, events)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(events[:n], []byte(DatabaseName+"-wal")) {
		t.Fatal("the watch missed the store's files")
	}
	if bytes.Contains(events[:n], []byte("-journal")) {
		t.Fatal("Create went through a rollback journal on disk")
	}
}
