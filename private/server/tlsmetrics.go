// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package server

import (
	"crypto/tls"

	"github.com/spacemonkeygo/monkit/v3"
)

// withHandshakeMetrics returns a copy of config that counts the negotiated
// TLS version and key exchange group of every incoming handshake, so we can
// see which peers do not use post-quantum key exchange (X25519MLKEM768).
func withHandshakeMetrics(config *tls.Config, kind string) *tls.Config {
	config = config.Clone()
	verify := config.VerifyConnection
	config.VerifyConnection = func(state tls.ConnectionState) error {
		mon.Event("tls_handshake",
			monkit.NewSeriesTag("kind", kind),
			monkit.NewSeriesTag("version", tls.VersionName(state.Version)),
			monkit.NewSeriesTag("curve", state.CurveID.String()),
		)
		if verify != nil {
			return verify(state)
		}
		return nil
	}
	return config
}
