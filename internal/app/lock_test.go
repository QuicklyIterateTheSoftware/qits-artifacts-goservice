package app_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// Two processes share the database: only one holds a named lock at a time.
func TestLockIsExclusiveUntilReleased(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	release, ok, err := app.Lock(ctx, pool, "gc:sweep")
	if err != nil || !ok {
		t.Fatalf("first lock: %v %v", ok, err)
	}
	if _, ok, err := app.Lock(ctx, pool, "gc:sweep"); err != nil || ok {
		t.Fatalf("a second holder got the lock: %v %v", ok, err)
	}
	other, ok, err := app.Lock(ctx, pool, "gc:other")
	if err != nil || !ok {
		t.Fatalf("another name was blocked: %v %v", ok, err)
	}
	other()
	release()
	again, ok, err := app.Lock(ctx, pool, "gc:sweep")
	if err != nil || !ok {
		t.Fatalf("the lock was not free after release: %v %v", ok, err)
	}
	again()
}
