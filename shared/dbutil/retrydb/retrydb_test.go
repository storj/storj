// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package retrydb_test

import (
	"io"
	"net"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"storj.io/storj/shared/dbutil/retrydb"
)

func TestShouldRetryNetworkErrors(t *testing.T) {
	for _, tc := range []struct {
		err     error
		retryTx bool
	}{
		{syscall.ECONNREFUSED, true},
		{&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, true},
		{io.EOF, false},
		{io.ErrUnexpectedEOF, false},
		{&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, false},
		{&net.OpError{Op: "read", Net: "tcp", Err: syscall.ETIMEDOUT}, false},
	} {
		require.False(t, retrydb.ShouldRetry(tc.err), tc.err)
		require.Equal(t, tc.retryTx, retrydb.ShouldRetryTransaction(tc.err), tc.err)
		require.True(t, retrydb.ShouldRetryIdempotent(tc.err), tc.err)
	}
}
