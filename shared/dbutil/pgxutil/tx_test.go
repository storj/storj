// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package pgxutil_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/errs"
	"go.uber.org/zap/zaptest"

	"storj.io/common/testcontext"
	"storj.io/storj/shared/dbutil/dbtest"
	"storj.io/storj/shared/dbutil/dx"
	"storj.io/storj/shared/dbutil/pgutil/pgerrcode"
	"storj.io/storj/shared/dbutil/pgxutil"
	"storj.io/storj/shared/dbutil/retrydb"
	"storj.io/storj/shared/dbutil/tempdb"
	"storj.io/storj/shared/dbutil/txutil"
	"storj.io/storj/shared/tagsql"
)

func TestRefusedConnection(t *testing.T) {
	ctx := t.Context()
	config, err := pgx.ParseConfig("host=127.0.0.1 sslmode=disable")
	require.NoError(t, err)
	dials := 0
	config.DialFunc = func(_ context.Context, network, _ string) (net.Conn, error) {
		dials++
		return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
	}
	db := tagsql.Wrap(stdlib.OpenDB(*config))
	defer func() { require.NoError(t, db.Close()) }()

	// dbx uses ShouldRetry in a loop with no limit or backoff.
	_, err = db.ExecContext(ctx, "SELECT 1")
	require.ErrorIs(t, err, syscall.ECONNREFUSED)
	require.Equal(t, 1, dials)
	require.False(t, retrydb.ShouldRetry(err))

	// Both transaction helpers allow ten retries after the first dial.
	dials = 0
	err = txutil.WithTx(ctx, db, nil, func(context.Context, tagsql.Tx) error { return nil })
	require.ErrorIs(t, err, syscall.ECONNREFUSED)
	require.Equal(t, 11, dials)

	dials = 0
	err = pgxutil.WithTx(ctx, db, func(context.Context, *pgxutil.Tx) error { return nil })
	require.ErrorIs(t, err, syscall.ECONNREFUSED)
	require.Equal(t, 11, dials)
}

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

		t.Run("queued writes run in order", func(t *testing.T) {
			require.NoError(t, pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				tx.EnqueueExec(`INSERT INTO items VALUES (20, 'twenty')`)
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM items WHERE id = 20`).Scan(&n); err != nil {
					return err
				}
				require.Equal(t, 1, n)

				// Reordered, the insert would fail on the row that the delete removes.
				tx.EnqueueExec(`DELETE FROM items WHERE id = 20`)
				result, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (20, 'again')`)
				if err != nil {
					return err
				}
				affected, err := result.RowsAffected()
				require.NoError(t, err)
				require.EqualValues(t, 1, affected)

				tx.EnqueueExec(`INSERT INTO items VALUES (21, 'twenty-one')`)
				if err := dx.Do(ctx, tx, dx.Query{Statement: `SELECT COUNT(*) FROM items WHERE id >= 20`, Do: dx.ScanRow(&n)}); err != nil {
					return err
				}
				require.Equal(t, 2, n)
				return nil
			}))
			require.Equal(t, 4, count(t))
			_, err := db.ExecContext(ctx, `DELETE FROM items WHERE id >= 20`)
			require.NoError(t, err)
		})

		t.Run("queued write fails at the next statement", func(t *testing.T) {
			err := pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				tx.EnqueueExec(`INSERT INTO items VALUES (1, 'duplicate')`)
				_, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (30, 'thirty')`)
				requireUniqueViolation(t, err)
				return err
			})
			requireUniqueViolation(t, err)
			require.Equal(t, 2, count(t))
		})

		t.Run("queued write fails before a query", func(t *testing.T) {
			err := pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				tx.EnqueueExec(`INSERT INTO items VALUES (1, 'duplicate')`)
				rows, err := tx.QueryContext(ctx, `SELECT id FROM items`)
				requireUniqueViolation(t, err)
				require.Nil(t, rows)
				return err
			})
			requireUniqueViolation(t, err)
			require.Equal(t, 2, count(t))
		})

		t.Run("queued write fails before a row query", func(t *testing.T) {
			for _, swallow := range []bool{true, false} {
				err := pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
					tx.EnqueueExec(`INSERT INTO items VALUES (1, 'duplicate')`)
					var n int
					err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&n)
					// pgx reports the canceled query as a bad connection, and CockroachDB's driver as canceled.
					require.True(t, errors.Is(err, driver.ErrBadConn) || errors.Is(err, context.Canceled), err)
					if swallow {
						return nil
					}
					return fmt.Errorf("count: %w", err)
				})
				// Only the write's error is reported, whether or not fn returns the query's.
				requireUniqueViolation(t, err)
				require.NotErrorIs(t, err, context.Canceled)
				require.NotErrorIs(t, err, driver.ErrBadConn)
				require.Equal(t, 2, count(t))
			}
		})

		t.Run("queued writes aren't dropped when sending fails", func(t *testing.T) {
			err := pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				tx.EnqueueExec(`INSERT INTO items VALUES (12, 'twelve')`)
				require.NoError(t, pgxutil.CloseConn(tx))
				_, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (13, 'thirteen')`)
				require.Error(t, err)
				// fn ignores the error, but the transaction must not commit without the write.
				return nil
			})
			require.Error(t, err)

			var n int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items WHERE id IN (12, 13)`).Scan(&n))
			require.Zero(t, n)
		})

		t.Run("fn's error is kept when it carries the failed writes", func(t *testing.T) {
			errClass := errs.Class("fn")
			err := pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				tx.EnqueueExec(`INSERT INTO items VALUES (1, 'duplicate')`)
				_, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (31, 'thirty-one')`)
				return errClass.Wrap(err)
			})
			requireUniqueViolation(t, err)
			require.True(t, errClass.Has(err), err)

			var n int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items WHERE id = 31`).Scan(&n))
			require.Zero(t, n)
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

		t.Run("checked writes", func(t *testing.T) {
			require.NoError(t, pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (50, 'fifty'), (51, 'fifty-one')`); err != nil {
					return err
				}
				tx.EnqueueExecExpectAffectedCount(2, "mark both", `
					UPDATE items SET label = label || '!' WHERE id IN (50, 51)
				`)
				tx.EnqueueExecExpectAffectedCount(1, "rename one", `UPDATE items SET label = $2 WHERE id = $1`, 50, "uno")
				return nil
			}))
			labels := map[int]string{}
			require.NoError(t, dx.WithRows(db.QueryContext(ctx, `SELECT id, label FROM items WHERE id IN (50, 51)`))(func(rows dx.Rows) error {
				for rows.Next() {
					var id int
					var label string
					if err := rows.Scan(&id, &label); err != nil {
						return err
					}
					labels[id] = label
				}
				return nil
			}))
			require.Equal(t, map[int]string{50: "uno", 51: "fifty-one!"}, labels)

			_, err := db.ExecContext(ctx, `DELETE FROM items WHERE id IN (50, 51)`)
			require.NoError(t, err)
		})

		t.Run("checked writes share a prepared statement", func(t *testing.T) {
			// The count is a parameter, so that every count shares one prepared statement.
			const update = `UPDATE items SET label = label WHERE id = ANY($1)`
			var prepared int
			require.NoError(t, pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				prepared = 0
				if _, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (70, 'seventy'), (71, 'seventy-one')`); err != nil {
					return err
				}
				for _, ids := range [][]int64{{}, {70}, {70, 71}} {
					tx.EnqueueExecExpectAffectedCount(int64(len(ids)), "touch", update, ids)
					if _, err := tx.ExecContext(ctx, `SELECT 1`); err != nil {
						return err
					}
				}
				return dx.WithRows(tx.QueryContext(ctx, `SELECT statement FROM pg_prepared_statements`))(func(rows dx.Rows) error {
					for rows.Next() {
						var statement string
						if err := rows.Scan(&statement); err != nil {
							return err
						}
						if strings.HasPrefix(statement, "WITH checked AS ("+update) {
							prepared++
						}
					}
					return nil
				})
			}))
			// CockroachDB doesn't list the statements that clients prepare.
			if db.Name() == tagsql.PostgresName {
				require.Equal(t, 1, prepared)
			}

			_, err := db.ExecContext(ctx, `DELETE FROM items WHERE id IN (70, 71)`)
			require.NoError(t, err)
		})

		t.Run("checked write fails the transaction", func(t *testing.T) {
			requireCount := func(t *testing.T, err error, affected int64) {
				var countErr *txutil.AffectedCountError
				require.ErrorAs(t, err, &countErr)
				require.Equal(t, txutil.AffectedCountError{Desc: "one item", Affected: affected, Expected: 1}, *countErr)
			}
			before := count(t)

			// The check fails before COMMIT, and nothing is committed.
			err := pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				tx.EnqueueExec(`INSERT INTO items VALUES (60, 'sixty')`)
				tx.EnqueueExecExpectAffectedCount(1, "one item", `DELETE FROM items WHERE id = $1`, 61)
				return nil
			})
			requireCount(t, err, 0)

			// It fails the next statement, and the transaction even if fn ignores the error.
			err = pgxutil.WithTx(ctx, db.DB, func(ctx context.Context, tx *pgxutil.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (60, 'sixty'), (61, 'sixty-one')`); err != nil {
					return err
				}
				tx.EnqueueExecExpectAffectedCount(1, "one item", `UPDATE items SET label = label WHERE id IN (60, 61)`)
				_, err := tx.ExecContext(ctx, `INSERT INTO items VALUES (62, 'sixty-two')`)
				requireCount(t, err, 2)
				return nil
			})
			requireCount(t, err, 2)
			require.Equal(t, before, count(t))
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
