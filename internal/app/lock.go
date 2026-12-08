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
// text; prefix it with the family ("gc:sweep").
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
