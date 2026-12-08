// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package pgxutil

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/zeebo/errs"

	"storj.io/storj/shared/dbutil/retrydb"
	"storj.io/storj/shared/dbutil/txutil"
	"storj.io/storj/shared/tagsql"
)

// Tx is a Postgres or CockroachDB transaction that costs fewer round trips than a tagsql.Tx,
// like tidbutil.Tx on TiDB. It sends BEGIN, and the writes queued with EnqueueExec, in front of its
// next batch (see SendBatch) or exec, or with COMMIT.
//
// A Tx runs on one pinned connection, and WithTx commits or rolls it back. It isn't safe for
// concurrent use.
type Tx struct {
	name    string
	conn    tagsql.Conn
	started bool
	pending pgx.Batch
	// err is the error sending BEGIN or the queued writes, which fails the transaction whatever fn
	// returns.
	err error
}

var _ tagsql.ExecQueryer = (*Tx)(nil)

// Name returns the driver name of the database.
func (tx *Tx) Name() string { return tx.name }

// due returns whether BEGIN or queued writes must be sent before the next statement.
func (tx *Tx) due() bool { return !tx.started || tx.pending.Len() > 0 }

// sendDue sends BEGIN and the queued writes, if they're due, with their own round trip.
func (tx *Tx) sendDue(ctx context.Context) error {
	if tx.err != nil || !tx.due() {
		return tx.err
	}
	return tx.SendBatch(ctx, &pgx.Batch{}, func(pgx.BatchResults) error { return nil })
}

// ExecContext runs query within the transaction, in the same round trip as BEGIN and the queued
// writes, if they're due.
func (tx *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if tx.err != nil {
		return nil, tx.err
	}
	if !tx.due() {
		return tx.conn.ExecContext(ctx, query, args...)
	}
	var batch pgx.Batch
	batch.Queue(query, args...)
	var tag pgconn.CommandTag
	err := tx.SendBatch(ctx, &batch, func(results pgx.BatchResults) (err error) {
		tag, err = results.Exec()
		return Error.Wrap(err)
	})
	if err != nil {
		return nil, err
	}
	return driver.RowsAffected(tag.RowsAffected()), nil
}

// QueryContext runs query within the transaction, after BEGIN and the queued writes, which cost a
// round trip of their own if they're due.
func (tx *Tx) QueryContext(ctx context.Context, query string, args ...any) (tagsql.Rows, error) {
	if err := tx.sendDue(ctx); err != nil {
		return nil, err
	}
	return tx.conn.QueryContext(ctx, query, args...)
}

// QueryRowContext runs query within the transaction, after BEGIN and the queued writes, which cost
// a round trip of their own if they're due.
func (tx *Tx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if err := tx.sendDue(ctx); err != nil {
		// A *sql.Row can't carry err, so the query runs with a canceled context, which fails it
		// rather than running it outside the transaction, and WithTx returns err.
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return tx.conn.QueryRowContext(canceled, query, args...)
	}
	return tx.conn.QueryRowContext(ctx, query, args...)
}

// SendBatch sends batch in one round trip, preceded by BEGIN if no statement opened the
// transaction yet and by the queued writes, and passes its results to read. A statement that fails
// fails the transaction.
func (tx *Tx) SendBatch(ctx context.Context, batch *pgx.Batch, read func(pgx.BatchResults) error) (err error) {
	defer mon.Task()(&ctx)(&err)

	if tx.err != nil {
		return tx.err
	}

	begins := !tx.started
	pending := tx.pending
	tx.pending = pgx.Batch{}

	var full pgx.Batch
	if begins {
		full.Queue("BEGIN")
	}
	full.QueuedQueries = append(full.QueuedQueries, pending.QueuedQueries...)
	full.QueuedQueries = append(full.QueuedQueries, batch.QueuedQueries...)

	return rawConn(ctx, tx.conn, func(conn *pgx.Conn) (err error) {
		results := conn.SendBatch(ctx, &full)
		defer func() {
			// Close repeats the error of a failed statement.
			if closeErr := results.Close(); err == nil {
				err = Error.Wrap(closeErr)
			}
		}()

		if begins {
			// Even if BEGIN fails, a rollback afterwards is harmless.
			tx.started = true
			if _, err := results.Exec(); err != nil {
				tx.err = Error.Wrap(err)
				return tx.err
			}
		}
		for range pending.Len() {
			if _, err := results.Exec(); err != nil {
				tx.err = Error.Wrap(err)
				return tx.err
			}
		}
		return read(results)
	})
}

// EnqueueExec queues a write, which is sent in front of the next statement of the transaction, or
// with COMMIT, so the writes run in order without a round trip of their own. QueryContext and
// QueryRowContext send it with a round trip of its own, so read with SendBatch or dx.Do after it.
func (tx *Tx) EnqueueExec(statement string, args ...any) {
	tx.pending.Queue(statement, args...)
}

// commit sends the queued writes and COMMIT in one round trip. It does nothing if no statement
// opened the transaction and none is queued.
func (tx *Tx) commit(ctx context.Context) (err error) {
	defer mon.Task()(&ctx)(&err)

	if !tx.started && tx.pending.Len() == 0 {
		return nil
	}

	var batch pgx.Batch
	batch.Queue("COMMIT")

	return tx.SendBatch(ctx, &batch, func(results pgx.BatchResults) error {
		tag, err := results.Exec()
		if err != nil {
			return Error.Wrap(err)
		}
		// COMMIT rolls back a transaction that a statement failed.
		if tag.String() == "ROLLBACK" {
			return Error.Wrap(pgx.ErrTxCommitRollback)
		}
		return nil
	})
}

// rollback rolls back the transaction, unless no statement opened it. A closed connection, such
// as one that a canceled statement closed, already rolled it back.
func (tx *Tx) rollback(ctx context.Context) (err error) {
	defer mon.Task()(&ctx)(&err)

	if !tx.started {
		return nil
	}
	if _, err := tx.conn.ExecContext(ctx, "ROLLBACK"); err != nil && !errors.Is(err, sql.ErrConnDone) && !errors.Is(err, driver.ErrBadConn) {
		return Error.Wrap(err)
	}
	return nil
}

// WithTx runs fn inside a Tx, at the database's default isolation, and commits the transaction if
// fn returns nil, or rolls it back otherwise. Like txutil.WithTx, it retries fn on retryable
// errors, up to 10 times within 5 minutes, so fn must be safe to run again.
func WithTx(ctx context.Context, db tagsql.DB, fn func(ctx context.Context, tx *Tx) error) (err error) {
	defer mon.Task()(&ctx)(&err)

	if name := db.Name(); name != tagsql.PostgresName && name != tagsql.CockroachName {
		return Error.New("WithTx requires a Postgres or CockroachDB database, got %q", name)
	}

	ctx = txutil.WithInsideTx(ctx)

	retries, err := txutil.Retry(retrydb.ShouldRetry, func() error {
		return runTxOnce(ctx, db, fn)
	})
	mon.IntVal("transaction_retries").Observe(int64(retries))
	return err
}

// runTxOnce runs fn inside a Tx on a pinned connection, and commits or rolls it back.
func runTxOnce(ctx context.Context, db tagsql.DB, fn func(ctx context.Context, tx *Tx) error) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return Error.Wrap(err)
	}
	defer func() {
		// Drop the connection if it's still in a transaction, because fn panicked or rollback failed.
		_ = rawConn(ctx, conn, func(conn *pgx.Conn) error {
			if conn.PgConn().TxStatus() != 'I' {
				return driver.ErrBadConn
			}
			return nil
		})
		if closeErr := conn.Close(); !errors.Is(closeErr, sql.ErrConnDone) {
			err = errs.Combine(err, closeErr)
		}
	}()

	tx := &Tx{name: db.Name(), conn: conn}
	err = fn(ctx, tx)
	if tx.err != nil {
		// Report only the failed BEGIN or writes, since fn's error follows from them, such as a
		// canceled query that callers would otherwise see as canceled.
		return errs.Combine(tx.err, tx.rollback(ctx))
	}
	if err != nil {
		return errs.Combine(err, tx.rollback(ctx))
	}
	if err := tx.commit(ctx); err != nil {
		return errs.Combine(err, tx.rollback(ctx))
	}
	return nil
}
