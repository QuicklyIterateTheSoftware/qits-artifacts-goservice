package oci

import (
	"context"
	"errors"
	"fmt"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The store lock.
//
// Distribution expects a read-only registry while blobs are swept. Two
// processes write one volume during every deploy, so a mutex in one process
// is not enough. The lock is a Postgres advisory lock on the service's
// database, which both processes share:
//
//   - a manifest PUT, and the store of a manifest copied from the Java
//     service, hold it shared, from before the store checks the manifest's
//     layers until the rows are written;
//   - Collect (delete manifests and tags, then sweep blobs) and the repair
//     hold it exclusively.
//
// Why only the manifest PUT: a sweep marks every blob a manifest names and
// then removes the rest. The one write that can end in a broken image is a
// manifest that is checked ("its layers exist") before the removal and
// stored after the mark. Under the lock that cannot happen: the PUT is
// either seen by the mark, or it comes after the sweep and its check then
// fails with MANIFEST_BLOB_UNKNOWN when a layer is gone. A blob upload, a
// mount and a blob copied from the Java service take no lock. They cannot
// break an image: at worst they leave a link to a blob the sweep removed,
// and the manifest PUT that follows is refused. The grace period keeps even
// that rare: the sweep keeps every blob whose file or link is young, and a
// HEAD or a mount by a pusher makes the blob young again (touch).
//
// The lock lives on one connection. A process that dies loses the
// connection, and Postgres frees its locks. A waiting exclusive request
// stops new shared ones, so a sweep is not starved by pushes.
//
// PATCH (the long request of a push) never waits. The body of a manifest
// PUT is read before the lock is asked for, so a slow client holds no lock.
const storeLockName = "oci:store"

// lockWait is how long a writer or a sweep waits for the store lock.
var lockWait = 2 * time.Minute

// errLockTimeout: the store lock did not come free in time.
var errLockTimeout = errors.New("oci: timed out waiting for the store lock")

// lockKey spells the lock as app.Lock does, so both name the same lock.
func lockKey(name string) string { return "qits-artifacts-goservice:" + name }

// lockStore takes the store lock, shared or exclusive, and waits for it at
// most lockWait. It returns the connection that holds the lock: the caller
// may run its row writes on it, so a writer needs one connection, not two.
// release frees the lock and the connection.
func (g *Registry) lockStore(ctx context.Context, shared bool) (conn *pgxpool.Conn, release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, lockWait)
	defer cancel()
	conn, err = g.db.Acquire(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("oci: store lock: %w", err)
	}
	take, free := "select pg_advisory_lock(hashtext($1))", "select pg_advisory_unlock(hashtext($1))"
	if shared {
		take, free = "select pg_advisory_lock_shared(hashtext($1))", "select pg_advisory_unlock_shared(hashtext($1))"
	}
	key := lockKey(storeLockName)
	if _, err := conn.Exec(ctx, take, key); err != nil {
		// The request may have been granted while it was cancelled: close
		// the connection, so the lock cannot stay behind.
		_ = conn.Conn().Close(context.Background())
		conn.Release()
		if ctx.Err() != nil {
			return nil, nil, errLockTimeout
		}
		return nil, nil, fmt.Errorf("oci: store lock: %w", err)
	}
	return conn, func() {
		bg, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := conn.Exec(bg, free, key); err != nil {
			// Not freed by the statement: close the session, which frees it.
			_ = conn.Conn().Close(context.Background())
		}
		conn.Release()
	}, nil
}

// lockTag takes the lock of one tag on conn, the connection that holds the
// store lock, and waits for it at most lockWait. A manifest PUT and the
// store of a copied manifest take it around the tag write and its row, so
// a copy that started before a push cannot set the tag back after it: the
// copy checks under the lock whether the tag is here, and leaves it so.
func (g *Registry) lockTag(ctx context.Context, conn *pgxpool.Conn, name, tag string) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, lockWait)
	defer cancel()
	// The two-key form with its own class: the tag is a client's string, and
	// must not reach the store lock or any lock of app.Lock.
	key := name + ":" + tag
	if _, err := conn.Exec(ctx, "select pg_advisory_lock($1::int4, hashtext($2))", app.LockClassOCITag, key); err != nil {
		// Granted while cancelled, maybe: close the session, which frees it.
		_ = conn.Conn().Close(context.Background())
		if ctx.Err() != nil {
			return nil, errLockTimeout
		}
		return nil, fmt.Errorf("oci: tag lock: %w", err)
	}
	return func() {
		bg, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := conn.Exec(bg, "select pg_advisory_unlock($1::int4, hashtext($2))", app.LockClassOCITag, key); err != nil {
			_ = conn.Conn().Close(context.Background())
		}
	}, nil
}
