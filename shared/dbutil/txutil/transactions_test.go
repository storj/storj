// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package txutil_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"storj.io/storj/shared/dbutil/txutil"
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
