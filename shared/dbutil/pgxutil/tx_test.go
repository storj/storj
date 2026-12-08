// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package pgxutil_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"storj.io/common/testcontext"
	"storj.io/storj/shared/dbutil/dbtest"
	"storj.io/storj/shared/dbutil/dx"
	"storj.io/storj/shared/dbutil/pgutil/pgerrcode"
	"storj.io/storj/shared/dbutil/pgxutil"
	"storj.io/storj/shared/dbutil/tempdb"
	"storj.io/storj/shared/tagsql"
)

func TestWithTx(t *testing.T) {
	dbtest.Run(t, func(ctx *testcontext.Context, t *testing.T, connstr string) {
		db, err := tempdb.OpenUnique(ctx, zaptest.NewLogger(t), connstr, "pgxutil-tx")
		require.NoError(t, err)
		defer ctx.Check(db.Close)
		if name := db.Name(); name != tagsql.PostgresName && name != tagsql.CockroachName {
			t.Skip("pgxutil.WithTx is only for Postgres and CockroachDB")
		}

		_, err = db.ExecContext(ctx, `CREATE TABLE items (id INT PRIMARY KEY, label TEXT)`)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `INSERT INTO items VALUES (1, 'one')`)
		require.NoError(t, err)

		count := func(t *testing.T) int {
			var n int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&n))
			return n
		}
		requireUniqueViolation := func(t *testing.T, err error) {
			require.Equal(t, "23505", pgerrcode.FromError(err))
		}

		t.Run("batch and queued writes", func(t *testing.T) {
			var label string
			var n int
			require.NoError(t, pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				// The batch sees the write before it in the transaction.
				if _, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (2, 'two')`); err != nil {
					return err
				}
				if err := dx.Do(ctx, tx,
					dx.Query{Statement: `SELECT label FROM items WHERE id = $1`, Args: []any{1}, Do: dx.ScanRow(&label)},
					dx.Query{Statement: `SELECT COUNT(*) FROM items`, Do: dx.ScanRow(&n)},
				); err != nil {
					return err
				}
				tx.EnqueueExec(`INSERT INTO items VALUES ($1, $2)`, 3, "three")
				return nil
			}))
			require.Equal(t, "one", label)
			require.Equal(t, 2, n)
			require.Equal(t, 3, count(t))
		})

		t.Run("batch first", func(t *testing.T) {
			var n int
			require.NoError(t, pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				if err := dx.Do(ctx, tx, dx.Query{Statement: `SELECT COUNT(*) FROM items`, Do: dx.ScanRow(&n)}); err != nil {
					return err
				}
				tx.EnqueueExec(`DELETE FROM items WHERE id = 3`)
				return nil
			}))
			require.Equal(t, 3, n)
			require.Equal(t, 2, count(t))
		})

		t.Run("failed begin fails the transaction", func(t *testing.T) {
			err := pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				_, err := tx.ExecContext(canceled, `INSERT INTO items VALUES (10, 'ten')`)
				require.Error(t, err)
				// The statements after it fail too, rather than run outside the transaction.
				_, err = tx.ExecContext(ctx, `INSERT INTO items VALUES (11, 'eleven')`)
				require.Error(t, err)
				return nil
			})
			require.Error(t, err)
			require.Equal(t, 2, count(t))
		})

		t.Run("rolled back when fn fails", func(t *testing.T) {
			errFailed := errors.New("failed")
			attempts := 0
			err := pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				//check-retry:ignore the attempts are what the test counts
				attempts++
				if _, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (4, 'four')`); err != nil {
					return err
				}
				tx.EnqueueExec(`INSERT INTO items VALUES (5, 'five')`)
				return errFailed
			})
			require.ErrorIs(t, err, errFailed)
			require.Equal(t, 1, attempts)
			require.Equal(t, 2, count(t))
		})

		t.Run("rolled back when a queued write fails", func(t *testing.T) {
			err := pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (6, 'six')`); err != nil {
					return err
				}
				tx.EnqueueExec(`INSERT INTO items VALUES (1, 'duplicate')`)
				return nil
			})
			requireUniqueViolation(t, err)
			require.Equal(t, 2, count(t))
		})

		t.Run("rolled back when a batch fails", func(t *testing.T) {
			err := pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				var batch pgx.Batch
				batch.Queue(`INSERT INTO items VALUES (7, 'seven')`)
				batch.Queue(`INSERT INTO items VALUES (1, 'duplicate')`)
				return tx.SendBatch(ctx, &batch, func(results pgx.BatchResults) error {
					for range batch.Len() {
						if _, err := results.Exec(); err != nil {
							return err
						}
					}
					return nil
				})
			})
			requireUniqueViolation(t, err)
			// The error isn't repeated by closing the batch's results.
			require.Equal(t, 1, strings.Count(err.Error(), "SQLSTATE 23505"), err)
			require.Equal(t, 2, count(t))
		})

		t.Run("retried on a retryable error", func(t *testing.T) {
			attempts := 0
			require.NoError(t, pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				//check-retry:ignore the attempts are what the test counts
				attempts++
				if _, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (8, 'eight')`); err != nil {
					return err
				}
				if attempts == 1 {
					return &pgconn.PgError{Code: "40001"}
				}
				return nil
			}))
			require.Equal(t, 2, attempts)
			require.Equal(t, 3, count(t))
			_, err := db.ExecContext(ctx, `DELETE FROM items WHERE id = 8`)
			require.NoError(t, err)
		})

		// A transaction that's abandoned, because its context is canceled between statements or fn
		// panics, doesn't stay open on its connection.
		t.Run("abandoned transactions", func(t *testing.T) {
			if db.Name() != tagsql.PostgresName {
				t.Skip("pg_stat_activity is only checked on Postgres")
			}
			// The check runs on its own connection, so that it can't use the one it checks.
			check, err := db.Conn(ctx)
			require.NoError(t, err)
			defer ctx.Check(check.Close)
			requireClosed := func(t *testing.T, pid int) {
				require.Eventually(t, func() bool {
					var n int
					require.NoError(t, check.QueryRowContext(ctx, `
						SELECT COUNT(*) FROM pg_stat_activity
						WHERE pid = $1 AND state LIKE 'idle in transaction%'
					`, pid).Scan(&n))
					return n == 0
				}, 5*time.Second, 10*time.Millisecond)
			}

			var pid int
			canceled, cancel := context.WithCancel(ctx)
			err = pgxutil.WithTx(canceled, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
					return err
				}
				cancel()
				_, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (9, 'nine')`)
				return err
			})
			// The canceled statement closes the connection.
			require.ErrorIs(t, err, driver.ErrBadConn)
			requireClosed(t, pid)

			require.Panics(t, func() {
				_ = pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
					if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
						return err
					}
					panic("abandoned")
				})
			})
			requireClosed(t, pid)
			require.Equal(t, 2, count(t))
		})
	})
}
