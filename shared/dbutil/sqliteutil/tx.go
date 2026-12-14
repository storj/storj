// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package sqliteutil

import (
	"context"

	"github.com/zeebo/errs"

	"storj.io/storj/shared/tagsql"
)

// WithTx commits the transaction only if cb returns nil.
func WithTx(ctx context.Context, db tagsql.DB, cb func(ctx context.Context, tx tagsql.Tx) error) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return errs.Wrap(err)
	}
	commit := false
	defer func() {
		if !commit {
			err = errs.Combine(err, errs.Wrap(tx.Rollback()))
		}
	}()
	if err := cb(ctx, tx); err != nil {
		return err
	}
	commit = true
	return errs.Wrap(tx.Commit())
}
