// Copyright (C) 2024 Storj Labs, Inc.
// See LICENSE for copying information.

package retrydb

import (
	"errors"
	"io"
	"net"
	"syscall"

	"github.com/go-sql-driver/mysql"
	pgxerrcode "github.com/jackc/pgerrcode"
	"github.com/spacemonkeygo/monkit/v3"

	"storj.io/storj/shared/dbutil/pgutil/pgerrcode"
)

var (
	mon = monkit.Package()
)

type operation int

const (
	statement operation = iota
	idempotentStatement
	transaction
)

// ShouldRetry indicates, given a query execution error, whether the query
// should be (and can safely be) retried.
func ShouldRetry(err error) bool {
	return shouldRetry(err, statement)
}

// ShouldRetryIdempotent indicates, given a query execution error, whether an
// idempotent query should be (and can safely be) retried.
func ShouldRetryIdempotent(err error) bool {
	return shouldRetry(err, idempotentStatement)
}

// ShouldRetryTransaction reports whether txutil.Retry should retry a transaction.
// It allows refused connections because txutil.Retry limits the number of attempts.
func ShouldRetryTransaction(err error) bool {
	return shouldRetry(err, transaction)
}

func shouldRetry(err error, op operation) bool {
	// MySQL/TiDB conflict and serialization codes are checked before the
	// SQLSTATE switch because pgerrcode.FromError pulls the SQLSTATE off a
	// *MySQLError and TiDB write conflicts surface as the generic "HY000",
	// which would otherwise hit the switch's default branch and short-circuit
	// the MySQL number check below.
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		switch mysqlErr.Number {
		// 1213 - InnoDB deadlock victim, safe to retry (ER_LOCK_DEADLOCK).
		// 8022 - The transaction commit fails and has been rolled back.
		// 9007/HY000 - TiDB write conflict; pessimistic txn lost a race.
		case 1213, 8022, 9007:
			return true
		default:
			return false
		}
	}

	// * 40001 (SerializationFailure) occurs when a transaction has conflicted
	//   with another one and should be retried.
	// * 40P01 (DeadlockDetected) occurs when a deadlock is detected and
	//   resolved by canceling one of them.
	// * 57P01 (AdminShutdown) occurs when the administrator is shutting down a
	//   PostgreSQL instance (after which, presumably, it will be brought back
	//   up again). CockroachDB also uses this to indicate that a node has
	//   rejoined the cluster but is not ready to accept connections.
	// * CR000 was issued in place of SerializationFailure in older
	//   versions of CockroachDB.
	switch pgerrcode.FromError(err) {
	case "CR000", pgxerrcode.SerializationFailure, pgxerrcode.DeadlockDetected, pgxerrcode.AdminShutdown:
		return true
	case "":
		// not a PostgreSQL error; continue
	default:
		return false
	}

	// A disconnect can leave the outcome unknown. Only idempotent
	// statements can be retried in that case.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		mon.Event("db_error_eof")
		return op == idempotentStatement
	}
	if errors.Is(err, syscall.ECONNRESET) {
		mon.Event("db_error_conn_reset")
		return op == idempotentStatement
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		// A refused dial never reached the database, but dbx retries
		// ordinary statements in a loop without a limit or backoff.
		mon.Event("db_error_conn_refused")
		return op == transaction || op == idempotentStatement
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		mon.Event("db_net_error")
		return op == idempotentStatement
	}

	return false
}
