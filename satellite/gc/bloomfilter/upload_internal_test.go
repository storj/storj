// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package bloomfilter

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"storj.io/common/pb"
	"storj.io/common/testrand"
	"storj.io/storj/satellite/internalpb"
	"storj.io/storj/shared/bloomfilter"
)

func TestWriteRetainInfo(t *testing.T) {
	filter := bloomfilter.NewOptimal(1000, 0.1)
	for range 100 {
		filter.Add(testrand.PieceID())
	}
	info := &RetainInfo{Filter: filter, Count: 100}
	nodeID := testrand.NodeID()
	creationDate := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	var buf bytes.Buffer
	require.NoError(t, writeRetainInfo(&buf, creationDate, nodeID, info))

	var decoded internalpb.RetainInfo
	require.NoError(t, pb.Unmarshal(buf.Bytes(), &decoded))
	require.Equal(t, filter.Bytes(), decoded.Filter)
	require.Equal(t, int64(100), decoded.PieceCount)
	require.Equal(t, nodeID, decoded.StorageNodeId)
	require.True(t, creationDate.Equal(decoded.CreationDate))
}
