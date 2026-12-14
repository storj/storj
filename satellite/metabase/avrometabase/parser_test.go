// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package avrometabase_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"storj.io/common/testrand"
	"storj.io/storj/satellite/metabase"
	"storj.io/storj/satellite/metabase/avrometabase"
)

func TestNodeAliasFromRecord(t *testing.T) {
	node := testrand.NodeID()
	record := map[string]any{"node_id": node.Bytes()}
	for _, alias := range []int64{0, math.MaxInt32} {
		record["node_alias"] = alias
		entry, err := avrometabase.NodeAliasFromRecord(t.Context(), record)
		require.NoError(t, err)
		require.Equal(t, metabase.NodeAliasEntry{ID: node, Alias: metabase.NodeAlias(alias)}, entry)
	}

	for _, alias := range []int64{-1, math.MaxInt32 + 1, 1<<32 + 1} {
		record["node_alias"] = map[string]any{"long": alias}
		entry, err := avrometabase.NodeAliasFromRecord(t.Context(), record)
		require.Error(t, err, "alias %d", alias)
		require.Zero(t, entry)
	}
}
