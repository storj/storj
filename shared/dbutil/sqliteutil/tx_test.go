// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package sqliteutil_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"storj.io/common/testcontext"
	"storj.io/storj/shared/dbutil/sqliteutil"
	"storj.io/storj/shared/tagsql"
)

func TestWithTx(t *testing.T) {
	ctx := testcontext.New(t)
	defer ctx.Cleanup()
	db := openMemDB(ctx, t)
	defer ctx.Check(db.Close)
	db.SetMaxOpenConns(1)
	execSQL(ctx, t, db, "PRAGMA foreign_keys=ON")
	execSQL(ctx, t, db, "CREATE TABLE parent (id INTEGER PRIMARY KEY)")
	execSQL(ctx, t, db, "CREATE TABLE child (id INTEGER REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED)")

	t.Run("rollback on callback error", func(t *testing.T) {
		stop := errors.New("stop")
		err := sqliteutil.WithTx(ctx, db, func(ctx context.Context, tx tagsql.Tx) error {
			_, err := tx.ExecContext(ctx, "INSERT INTO parent VALUES (1)")
			require.NoError(t, err)
			return stop
		})
		require.ErrorIs(t, err, stop)
		var count int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM parent").Scan(&count))
		require.Zero(t, count)
	})

	t.Run("report deferred constraint failure", func(t *testing.T) {
		err := sqliteutil.WithTx(ctx, db, func(ctx context.Context, tx tagsql.Tx) error {
			_, err := tx.ExecContext(ctx, "INSERT INTO child VALUES (2)")
			require.NoError(t, err)
			return nil
		})
		require.True(t, sqliteutil.IsConstraintError(err), err)
	})
}
