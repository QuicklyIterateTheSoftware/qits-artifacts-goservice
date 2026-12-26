package testkit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// databaseSlots is how many test package processes may hold a test database
// at once. Every package gets its own database of about 11 MB on one shared
// Postgres, and pgtest stops the server at 300 MB of data. On a machine with
// many CPUs 24 packages ran at once and took 338 MB; with 8 it is 176 MB
// (qits-5445).
const databaseSlots = 8

var (
	slotMu sync.Mutex
	// slot is the locked file of this process. It stays open until the
	// process ends; the kernel then frees the lock, after a crash too.
	slot    *os.File
	slotErr error
)

// DSN is pgtest.DSN behind a slot: the first call in the process waits until
// fewer than databaseSlots other test processes hold a database. Tests get
// their database here, never from pgtest.DSN.
func DSN(t testing.TB) string {
	t.Helper()
	if err := holdSlot(); err != nil {
		t.Fatalf("taking a test database slot: %v", err)
	}
	return pgtest.DSN(t)
}

// holdSlot takes one slot for the process, once. A second slot per process
// could deadlock. A failure is kept, so every test that needs a database
// fails with it.
func holdSlot() error {
	slotMu.Lock()
	defer slotMu.Unlock()
	if slot == nil && slotErr == nil {
		// pgtest shares its server per user and temporary directory, so the
		// slots do too. go test's -timeout bounds the wait.
		dir := filepath.Join(os.TempDir(), fmt.Sprintf("qits-artifacts-goservice-test-slots-%d", os.Getuid()))
		slot, slotErr = takeSlot(context.Background(), dir, databaseSlots)
	}
	return slotErr
}

// takeSlot locks the first free file of the count slot files in dir, waiting
// for one until ctx ends. Closing the file frees the slot. Child processes do
// not inherit the lock: os.OpenFile sets close-on-exec.
func takeSlot(ctx context.Context, dir string, count int) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	for {
		for i := range count {
			f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("slot-%d", i)), os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				return nil, err
			}
			err = tryLock(f)
			if err == nil {
				return f, nil
			}
			_ = f.Close()
			if !errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, fmt.Errorf("locking %s: %w", f.Name(), err)
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// tryLock takes an exclusive lock on f without waiting.
func tryLock(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
