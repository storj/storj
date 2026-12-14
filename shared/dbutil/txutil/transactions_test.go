// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package txutil_test

import (
	"context"
	"errors"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"

	"storj.io/storj/shared/dbutil/txutil"
	"storj.io/storj/shared/tagsql"
)

func TestRetry(t *testing.T) {
	errRetryable := errors.New("retryable")
	errFinal := errors.New("final")
	shouldRetry := func(err error) bool { return errors.Is(err, errRetryable) }

	t.Run("succeeds", func(t *testing.T) {
		retries, err := txutil.Retry(shouldRetry, func() error { return nil })
		require.NoError(t, err)
		require.Zero(t, retries)
	})

	t.Run("retries until it succeeds", func(t *testing.T) {
		attempts := 0
		retries, err := txutil.Retry(shouldRetry, func() error {
			attempts++
			if attempts < 3 {
				return errRetryable
			}
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 2, retries)
		require.Equal(t, 3, attempts)
	})

	t.Run("doesn't retry other errors", func(t *testing.T) {
		attempts := 0
		retries, err := txutil.Retry(shouldRetry, func() error {
			attempts++
			return errFinal
		})
		require.ErrorIs(t, err, errFinal)
		require.Zero(t, retries)
		require.Equal(t, 1, attempts)
	})

	t.Run("stops after 10 retries", func(t *testing.T) {
		attempts := 0
		retries, err := txutil.Retry(shouldRetry, func() error {
			attempts++
			return errRetryable
		})
		require.ErrorIs(t, err, errRetryable)
		require.Equal(t, 10, retries)
		require.Equal(t, 11, attempts)
	})
}

func TestWithTxRollsBackOnPanic(t *testing.T) {
	ctx := t.Context()
	db, err := tagsql.Open(ctx, "sqlite3", ":memory:", nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY)")
	require.NoError(t, err)

	require.PanicsWithValue(t, "stop", func() {
		_ = txutil.WithTx(ctx, db, nil, func(ctx context.Context, tx tagsql.Tx) error {
			_, err := tx.ExecContext(ctx, "INSERT INTO items VALUES (1)")
			require.NoError(t, err)
			panic("stop")
		})
	})
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM items").Scan(&count))
	require.Zero(t, count)
}
