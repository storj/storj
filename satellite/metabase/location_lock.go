// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase

import (
	"cmp"
	"context"
	"database/sql"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/zeebo/errs"

	"storj.io/storj/shared/dbutil"
	"storj.io/storj/shared/dbutil/dx"
	"storj.io/storj/shared/dbutil/pgxutil"
	"storj.io/storj/shared/tagsql"
)

// Writes to an object's location on Postgres take a transaction-scoped advisory lock of the
// location first. Postgres's read committed transactions would otherwise let two writes that both
// read the location's latest version commit, so that a conditional write (If-Match or
// If-None-Match) could pass its condition against a version that another write replaced in the
// meantime. A statement that runs after the lock is taken reads what the previous holders
// committed.
//
// Conditional writes and writes that replace the unversioned object take the lock exclusively, and
// other writes take it shared: such a write waits for the writes in progress and makes later ones
// wait for it, so that none commits between its check and its write, and two writes can't both
// replace the same unversioned object. Versioned writes without a condition don't wait for each
// other.
//
// CockroachDB's transactions are serializable, which already makes such writes conflict.
//
// TiDB locks a key of each location instead: the key of version 0, which no object has. Its
// pessimistic transactions lock a key that a locking point read finds no row at, so the key works
// as a lock of the location even when the location has no rows to lock.

// locationLockKey returns the advisory lock key of a location. Two locations whose keys collide
// only wait for each other.
func locationLockKey(loc ObjectLocation) int64 {
	h := fnv.New64a()
	_, _ = h.Write(loc.ProjectID[:])
	_, _ = h.Write([]byte(loc.BucketName))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(loc.ObjectKey))
	return int64(h.Sum64())
}

// locationLockKeys returns the advisory lock keys of the locations, sorted, so that transactions
// that lock several locations take the locks in the same order.
func locationLockKeys(locs ...ObjectLocation) []int64 {
	keys := make([]int64, 0, len(locs))
	for _, loc := range locs {
		keys = append(keys, locationLockKey(loc))
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// locksLocations returns whether writes to locations take advisory locks.
func (p *PostgresAdapter) locksLocations() bool {
	return p.impl == dbutil.Postgres
}

// postgresLockFunction returns the function that takes the advisory lock of a location,
// exclusively or shared.
func postgresLockFunction(exclusive bool) string {
	if exclusive {
		return "pg_advisory_xact_lock"
	}
	return "pg_advisory_xact_lock_shared"
}

// postgresLockLocationsFrom returns a FROM clause that takes the advisory locks of keys,
// exclusively or shared, which a statement without other parameters uses to take the locks before
// it runs, and its arguments. The keys are parameters, so that the statement is the same for every
// location.
func postgresLockLocationsFrom(keys []int64, exclusive bool) (string, []any) {
	calls := make([]string, len(keys))
	args := make([]any, len(keys))
	for i, key := range keys {
		calls[i] = postgresLockFunction(exclusive) + "($" + strconv.Itoa(i+1) + ")"
		args[i] = key
	}
	return " FROM (SELECT " + strings.Join(calls, ", ") + ") AS location_locks", args
}

// queryLocked runs query on Postgres after taking the advisory lock of loc, exclusively or shared.
// The lock and the query are sent as one batch, which costs no more round trips than the query
// alone, and runs as one implicit transaction, which holds the lock until the query is done. On
// other databases it runs the query alone.
func (p *PostgresAdapter) queryLocked(ctx context.Context, loc ObjectLocation, exclusive bool, query string, args []any, scan func(tagsql.Rows) error) error {
	if !p.locksLocations() {
		return withRows(p.db.QueryContext(ctx, query, args...))(scan)
	}
	return pgxutil.Conn(ctx, p.db, func(conn *pgx.Conn) (err error) {
		var batch pgx.Batch
		batch.Queue(`SELECT `+postgresLockFunction(exclusive)+`($1)`, locationLockKey(loc))
		batch.Queue(query, args...)

		results := conn.SendBatch(ctx, &batch)
		defer func() { err = errs.Combine(err, results.Close()) }()

		if _, err := results.Exec(); err != nil {
			return err
		}
		rows, err := results.Query()
		return withRows(pgxRows{rows: rows}, err)(scan)
	})
}

// pgxRows makes pgx.Rows a tagsql.Rows.
type pgxRows struct {
	rows pgx.Rows
}

var _ tagsql.Rows = pgxRows{}

func (r pgxRows) Close() error { r.rows.Close(); return nil }
func (r pgxRows) Err() error   { return r.rows.Err() }
func (r pgxRows) Next() bool   { return r.rows.Next() }

func (r pgxRows) Scan(dest ...any) error { return r.rows.Scan(dest...) }

func (r pgxRows) NextResultSet() bool { return false }

func (r pgxRows) Columns() ([]string, error) {
	fields := r.rows.FieldDescriptions()
	columns := make([]string, len(fields))
	for i, field := range fields {
		columns[i] = field.Name
	}
	return columns, nil
}

func (r pgxRows) ColumnTypes() ([]*sql.ColumnType, error) {
	return nil, Error.New("column types aren't available from a pgx batch")
}

// tidbLockLocationsQuery returns the query that locks the locations in a TiDB transaction. A
// statement that runs after it reads what the previous holder of a lock committed, if it's a
// locking read.
func tidbLockLocationsQuery(locs []ObjectLocation) dx.Query {
	slices.SortFunc(locs, func(a, b ObjectLocation) int {
		return cmp.Compare(locationLockKey(a), locationLockKey(b))
	})
	locs = slices.CompactFunc(locs, func(a, b ObjectLocation) bool { return a == b })

	tuples := make([]string, len(locs))
	args := make([]any, 0, 3*len(locs))
	for i, loc := range locs {
		tuples[i] = "(?, ?, ?, 0)"
		args = append(args, loc.ProjectID, loc.BucketName, loc.ObjectKey)
	}
	return dx.Query{
		Statement: `
			SELECT 1 FROM objects
			WHERE (project_id, bucket_name, object_key, version) IN (` + strings.Join(tuples, ", ") + `)
			FOR UPDATE`,
		Args: args,
		// This SELECT produces a result set even though version zero never exists.
		// Consume it so dx can batch it with the other precommit reads.
		Do: func(rows dx.Rows) error {
			for rows.Next() {
			}
			return rows.Err()
		},
	}
}
