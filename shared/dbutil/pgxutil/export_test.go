// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package pgxutil

// CloseConn closes the connection of tx, so that sending on it fails before anything is sent.
func CloseConn(tx *Tx) error { return tx.conn.Close() }
