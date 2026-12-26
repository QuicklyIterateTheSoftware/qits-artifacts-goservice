package testkit

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// At most as many takers as there are slots hold one, and a closed file frees
// its slot for a waiting taker (qits-5445).
func TestTakeSlot(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var held []*os.File
	seen := map[string]bool{}
	for range databaseSlots {
		f, err := takeSlot(ctx, dir, databaseSlots)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if seen[f.Name()] {
			t.Fatalf("%s was taken twice", f.Name())
		}
		seen[f.Name()] = true
		held = append(held, f)
	}

	short, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if f, err := takeSlot(short, dir, databaseSlots); !errors.Is(err, context.DeadlineExceeded) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("with every slot taken: %v, want the deadline error", err)
	}

	type taken struct {
		f   *os.File
		err error
	}
	ninth := make(chan taken, 1)
	go func() {
		f, err := takeSlot(ctx, dir, databaseSlots)
		ninth <- taken{f, err}
	}()
	// Time for the ninth to find every slot taken. The test passes without it
	// too.
	time.Sleep(100 * time.Millisecond)
	select {
	case got := <-ninth:
		t.Fatalf("a ninth taker did not wait: %v", got.err)
	default:
	}
	freed := held[3].Name()
	if err := held[3].Close(); err != nil {
		t.Fatal(err)
	}
	got := <-ninth
	if got.err != nil {
		t.Fatal(got.err)
	}
	defer got.f.Close()
	if got.f.Name() != freed {
		t.Fatalf("the ninth taker got %s, want the freed %s", got.f.Name(), freed)
	}
}
