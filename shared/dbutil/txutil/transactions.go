// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

// Package txutil provides safe transaction-encapsulation functions which have retry
// semantics as necessary.
package txutil

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/spacemonkeygo/monkit/v3"
	"github.com/zeebo/errs"

	"storj.io/storj/shared/dbutil/retrydb"
	"storj.io/storj/shared/tagsql"
)

var mon = monkit.Package()

// AffectedCountError is the error of a write that pgxutil.Tx or tidbutil.Tx queued with a check of
// the number of rows it affects, and that affected a different number.
type AffectedCountError struct {
	Desc     string
	Affected int64
	Expected int64
}

func (e *AffectedCountError) Error() string {
	return fmt.Sprintf("%s affected %d rows, expected %d", e.Desc, e.Affected, e.Expected)
}

// WithTx starts a transaction on the given sql.DB. The transaction is started in the appropriate
// manner, and will be restarted if appropriate. While in the transaction, fn is called with a
// handle to the transaction in order to make use of it. If fn returns an error, the transaction
// is rolled back. If fn returns nil, the transaction is committed.
//
// If fn has any side effects outside of changes to the database, they must be idempotent! fn may
// be called more than one time.
func WithTx(ctx context.Context, db tagsql.DB, txOpts *sql.TxOptions, fn func(context.Context, tagsql.Tx) error) (err error) {
	defer mon.Task()(&ctx)(&err)
	ctx = WithInsideTx(ctx)

	// Only the error of the transaction decides a retry, not the error of its rollback.
	var rollbackErr error
	retries, err := Retry(retrydb.ShouldRetryTransaction, func() (err error) {
		err, rollbackErr = withTxOnce(ctx, db, txOpts, fn)
		return err
	})
	mon.IntVal("transaction_retries").Observe(int64(retries))
	return errs.Wrap(errs.Combine(err, rollbackErr))
}

// Retry runs attempt until it succeeds or fails with an error that shouldRetry doesn't retry, up
// to 10 retries within 5 minutes, and returns the number of retries and the last error. When the
// limits stop a retry, the error says so.
func Retry(shouldRetry func(error) bool, attempt func() error) (retries int, err error) {
	start := time.Now()
	for retries = 0; ; retries++ {
		err = attempt()
		if err == nil || !shouldRetry(err) {
			return retries, err
		}
		if dur := time.Since(start); dur >= 5*time.Minute || retries >= 10 {
			return retries, errs.Combine(err, errs.New("unable to retry: duration:%v attempts:%d", dur, retries+1))
		}
	}
}

// withTxOnce creates a transaction, ensures that it is eventually released (commit or rollback)
// and passes it to the provided callback. It does not handle retries or anything, delegating
// that to callers.
func withTxOnce(ctx context.Context, db tagsql.DB, txOpts *sql.TxOptions, fn func(context.Context, tagsql.Tx) error) (err, rollbackErr error) {
	defer mon.Task()(&ctx)(&err)

	tx, err := db.BeginTx(ctx, txOpts)
	if err != nil {
		return errs.Wrap(err), nil
	}
	commit := false
	defer func() {
		if !commit {
			rollbackErr = tx.Rollback()
		}
	}()

	if err := fn(ctx, tx); err != nil {
		return err, nil
	}
	commit = true
	return tx.Commit(), nil
}

type insideTx struct{}

// WithInsideTx returns ctx marked as being inside a transaction. WithTx sets
// this automatically; other transaction helpers (e.g. tidbutil.WithTx) call
// it directly so IsInsideTx sees the same marker regardless of which helper
// opened the transaction.
func WithInsideTx(ctx context.Context) context.Context {
	return context.WithValue(ctx, insideTx{}, insideTx{})
}

// IsInsideTx returns whether ctx is from a WithTx call (or any helper that
// propagates the marker via WithInsideTx).
func IsInsideTx(ctx context.Context) bool {
	k := ctx.Value(insideTx{})
	return k != nil
}
