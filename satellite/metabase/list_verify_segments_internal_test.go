// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"storj.io/common/uuid"
)

type verifySegmentsAdapter struct {
	Adapter
	segments []VerifySegment
}

func (a verifySegmentsAdapter) ListVerifySegments(_ context.Context, opts ListVerifySegments) ([]VerifySegment, error) {
	var result []VerifySegment
	for _, seg := range a.segments {
		if opts.CursorStreamID.Less(seg.StreamID) || (seg.StreamID == opts.CursorStreamID && opts.CursorPosition.Less(seg.Position)) {
			result = append(result, seg)
			if len(result) == opts.Limit {
				break
			}
		}
	}
	return result, nil
}

func TestListVerifySegmentsAcrossAdapters(t *testing.T) {
	segments := []VerifySegment{
		{StreamID: uuid.UUID{1}},
		{StreamID: uuid.UUID{2}},
		{StreamID: uuid.UUID{2}, Position: SegmentPosition{Index: 1}},
		{StreamID: uuid.UUID{3}},
	}
	db := &DB{adapters: []Adapter{
		verifySegmentsAdapter{segments: []VerifySegment{segments[2], segments[3]}},
		verifySegmentsAdapter{segments: segments[:2]},
	}}
	for _, limit := range []int{1, 2, 3} {
		opts := ListVerifySegments{Limit: limit}
		for i := 0; i < len(segments); i += limit {
			page, err := db.ListVerifySegments(t.Context(), opts)
			require.NoError(t, err)
			require.Equal(t, segments[i:min(i+limit, len(segments))], page.Segments)
			last := page.Segments[len(page.Segments)-1]
			opts.CursorStreamID, opts.CursorPosition = last.StreamID, last.Position
		}
		page, err := db.ListVerifySegments(t.Context(), opts)
		require.NoError(t, err)
		require.Empty(t, page.Segments)
	}
}
