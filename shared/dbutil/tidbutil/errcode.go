// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package tidbutil

import (
	"errors"
	"strings"

	"github.com/go-sql-driver/mysql"

	"storj.io/storj/shared/dbutil/retrydb"
)

const myErrorClassConstraintViolation = "23"

// MySQL server error numbers. See
// https://dev.mysql.com/doc/mysql-errors/8.0/en/server-error-reference.html.
const (
	myErrBadNullError    = 1048 // ER_BAD_NULL_ERROR: column cannot be NULL.
	myErrDupEntry        = 1062 // ER_DUP_ENTRY: duplicate key value.
	myErrUnknown         = 1105 // ER_UNKNOWN_ERROR: TiDB uses this for several unrelated failures.
	myErrLockWaitTimeout = 1205 // ER_LOCK_WAIT_TIMEOUT: lock acquisition timed out.
	myErrSubquery1Row    = 1242 // ER_SUBQUERY_NO_1_ROW: subquery returns more than 1 row.
)

// errorCodeFrom returns the SQLSTATE error code from the given error, if any.
func errorCodeFrom(err error) string {
	var myerr *mysql.MySQLError
	if errors.As(err, &myerr) {
		return string(myerr.SQLState[:])
	}
	return ""
}

// IsConstraintViolation returns true if provided error belongs to Integrity
// Constraint Violation, Class 23.
func IsConstraintViolation(err error) bool {
	return strings.HasPrefix(errorCodeFrom(err), myErrorClassConstraintViolation)
}

// IsDuplicateEntry returns true if the error is a duplicate key violation
// (MySQL errno 1062).
func IsDuplicateEntry(err error) bool {
	var myerr *mysql.MySQLError
	if errors.As(err, &myerr) {
		return myerr.Number == myErrDupEntry
	}
	return false
}

// isSubqueryRows returns whether err is a subquery returning more than one row (MySQL errno 1242),
// which is how a guard of checked writes fails.
func isSubqueryRows(err error) bool {
	var myerr *mysql.MySQLError
	return errors.As(err, &myerr) && myerr.Number == myErrSubquery1Row
}

// IsNotNullViolation returns true if the error is a "column cannot be NULL"
// violation (MySQL errno 1048).
func IsNotNullViolation(err error) bool {
	var myerr *mysql.MySQLError
	if errors.As(err, &myerr) {
		return myerr.Number == myErrBadNullError
	}
	return false
}

// IsInvalidSyntax returns whether the query syntax is invalid.
func IsInvalidSyntax(err error) bool {
	code := errorCodeFrom(err)
	return code == "42000" || code == "42601"
}

// isTransactionConflict accepts only server responses that rule out a
// successful commit. A transport failure during the drain cannot do that.
func isTransactionConflict(err error) bool {
	var myerr *mysql.MySQLError
	if !errors.As(err, &myerr) {
		return false
	}
	return retrydb.ShouldRetry(myerr) || myerr.Number == myErrLockWaitTimeout || isPessimisticLockRetryLimit(myerr)
}

// isPessimisticLockRetryLimit identifies a locking read that exhausted TiDB's
// internal retries. Only the whole transaction may be retried after rollback.
func isPessimisticLockRetryLimit(myerr *mysql.MySQLError) bool {
	if myerr.Number != myErrUnknown {
		return false
	}
	// 1105 is generic. Allow TiDB's [component:code] prefix and diagnostic
	// suffix, but do not match an unrelated message quoting this text.
	message := strings.TrimSpace(myerr.Message)
	if strings.HasPrefix(message, "[") {
		_, message, _ = strings.Cut(message, "]")
	}
	reason, _, _ := strings.Cut(message, ":")
	return strings.EqualFold(strings.TrimSpace(reason), "pessimistic lock retry limit reached")
}
