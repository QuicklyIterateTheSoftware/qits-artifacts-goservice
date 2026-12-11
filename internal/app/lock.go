package app

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Acquirer hands out one database connection. *db.Pool is one.
type Acquirer interface {
	Acquire(ctx context.Context) (*pgxpool.Conn, error)
}

// Lock takes a Postgres advisory lock on the service's database, which both
// processes of a start-first deploy share. Use it for work that must run
// once at a time (a GC sweep, a backfill). It does not wait: ok is false
// when the other process holds the lock. Call release when the work is done.
//
// The lock lives on one connection, held until release. name is any fixed
// text; prefix it with the family ("gc:sweep"). Never a text a client
// chose: such locks take the two-key form with a class of their own (see
// the classes below), which never meets this one-key form.
func Lock(ctx context.Context, pool Acquirer, name string) (release func(), ok bool, err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	key := "qits-artifacts-goservice:" + name
	if err := conn.QueryRow(ctx, "select pg_try_advisory_lock(hashtext($1))", key).Scan(&ok); err != nil || !ok {
		conn.Release()
		return nil, false, err
	}
	return func() {
		_, _ = conn.Exec(context.Background(), "select pg_advisory_unlock(hashtext($1))", key)
		conn.Release()
	}, true, nil
}

// The classes of the two-key advisory locks (pg_advisory_lock(class, key)).
// A lock whose key comes from a client's string (a tag, a package name) uses
// one of them, so no client string can reach a lock of the one-key form:
// Lock, the OCI store lock, the migrator.
const (
	// 1 was the OCI tag lock, which only held off the copy from the Java
	// service.
	LockClassNPMPackage = 2
	LockClassPath       = 3 // files: one stored_file path
)
