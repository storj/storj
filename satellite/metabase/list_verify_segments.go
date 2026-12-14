// Copyright (C) 2022 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase

import (
	"context"
	"time"

	"storj.io/common/storj"
	"storj.io/common/uuid"
	"storj.io/storj/shared/dbutil/pgutil"
	"storj.io/storj/shared/tagsql"
)

// ListVerifyLimit is the maximum number of items the client can request for listing.
const ListVerifyLimit = intLimitRange(100000)

// ListVerifySegments contains arguments necessary for listing stream segments.
type ListVerifySegments struct {
	CursorStreamID uuid.UUID
	CursorPosition SegmentPosition

	StreamIDs []uuid.UUID
	Limit     int

	CreatedAfter  *time.Time
	CreatedBefore *time.Time

	AsOfSystemTime     time.Time
	AsOfSystemInterval time.Duration
}

// ListVerifySegmentsResult is the result of ListVerifySegments.
type ListVerifySegmentsResult struct {
	Segments []VerifySegment
}

// VerifySegment result of listing segments for verifying remote segments.
type VerifySegment struct {
	StreamID uuid.UUID
	Position SegmentPosition

	CreatedAt  time.Time
	RepairedAt *time.Time

	RootPieceID storj.PieceID
	Redundancy  storj.RedundancyScheme

	AliasPieces AliasPieces
}

func (opts *ListVerifySegments) getQueryAndParametersPostgres(asof string) (string, []any) {
	if len(opts.StreamIDs) == 0 {
		return `
		SELECT
			stream_id, position,
			created_at, repaired_at,
			root_piece_id, redundancy,
			remote_alias_pieces
		FROM segments
		` + asof + `
		WHERE
			(stream_id, position) > ($1, $2) AND
			inline_data IS NULL AND
			remote_alias_pieces IS NOT NULL AND
			(segments.expires_at IS NULL OR segments.expires_at > now()) AND
			($3::TIMESTAMPTZ IS NULL OR segments.created_at > $3) AND -- created after
			($4::TIMESTAMPTZ IS NULL OR segments.created_at < $4)     -- created before
		ORDER BY stream_id ASC, position ASC
		LIMIT $5
	`, []any{
			opts.CursorStreamID,
			opts.CursorPosition,
			opts.CreatedAfter,
			opts.CreatedBefore,
			opts.Limit,
		}
	}
	return `
		SELECT
			segments.stream_id, segments.position,
			segments.created_at, segments.repaired_at,
			segments.root_piece_id, segments.redundancy,
			segments.remote_alias_pieces
		FROM segments
		` + asof + `
		WHERE
			stream_id = ANY($1) AND
			(segments.stream_id, segments.position) > ($2, $3) AND
			segments.inline_data IS NULL AND
			segments.remote_alias_pieces IS NOT NULL AND
			(segments.expires_at IS NULL OR segments.expires_at > now()) AND
			($4::TIMESTAMPTZ IS NULL OR segments.created_at > $4) AND -- created after
			($5::TIMESTAMPTZ IS NULL OR segments.created_at < $5)     -- created before
		ORDER BY segments.stream_id ASC, segments.position ASC
		LIMIT $6
	`, []any{
		pgutil.UUIDArray(opts.StreamIDs),
		opts.CursorStreamID,
		opts.CursorPosition,
		opts.CreatedAfter,
		opts.CreatedBefore,
		opts.Limit,
	}
}

func (opts *ListVerifySegments) getTiDBQueryAndParameters(asOf string) (string, []any) {
	parameters := make([]any, 0, len(opts.StreamIDs)+7)
	streamFilter := ""
	if len(opts.StreamIDs) > 0 {
		streamFilter = "stream_id IN (" + tidbPlaceholders(len(opts.StreamIDs)) + ") AND"
		for _, sid := range opts.StreamIDs {
			parameters = append(parameters, sid)
		}
	}
	parameters = append(parameters,
		opts.CursorStreamID, opts.CursorPosition,
		opts.CreatedAfter, opts.CreatedAfter,
		opts.CreatedBefore, opts.CreatedBefore,
		opts.Limit,
	)
	return `
		SELECT
			stream_id, position,
			created_at, repaired_at,
			root_piece_id, redundancy,
			remote_alias_pieces
		FROM segments
		` + asOf + `
		WHERE
			` + streamFilter + `
			(stream_id, position) > (?, ?) AND
			inline_data IS NULL AND
			remote_alias_pieces IS NOT NULL AND
			(expires_at IS NULL OR expires_at > NOW(6)) AND
			(? IS NULL OR created_at > ?) AND
			(? IS NULL OR created_at < ?)
		ORDER BY stream_id ASC, position ASC
		LIMIT ?
	`, parameters
}

// ListVerifySegments lists specified stream segments.
func (db *DB) ListVerifySegments(ctx context.Context, opts ListVerifySegments) (result ListVerifySegmentsResult, err error) {
	defer mon.Task()(&ctx)(&err)

	if opts.Limit <= 0 {
		return ListVerifySegmentsResult{}, ErrInvalidRequest.New("invalid limit: %d", opts.Limit)
	}
	ListVerifyLimit.Ensure(&opts.Limit)
	for _, adapter := range db.adapters {
		segments, err := adapter.ListVerifySegments(ctx, opts)
		if err != nil {
			return ListVerifySegmentsResult{}, Error.Wrap(err)
		}
		result.Segments = mergeVerifySegments(result.Segments, segments, opts.Limit)
	}
	return result, nil
}

// mergeVerifySegments keeps the first limit segments in cursor order.
// Each adapter already returns a sorted page of at most limit segments.
func mergeVerifySegments(a, b []VerifySegment, limit int) []VerifySegment {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	n := min(len(a)+len(b), limit)
	page := make([]VerifySegment, 0, n)
	for len(a) > 0 && len(b) > 0 && len(page) < n {
		if a[0].StreamID.Less(b[0].StreamID) || (a[0].StreamID == b[0].StreamID && a[0].Position.Less(b[0].Position)) {
			page = append(page, a[0])
			a = a[1:]
		} else {
			page = append(page, b[0])
			b = b[1:]
		}
	}
	page = append(page, a[:min(len(a), n-len(page))]...)
	return append(page, b[:n-len(page)]...)
}

// ListVerifySegments lists the segments in a specified stream.
func (p *PostgresAdapter) ListVerifySegments(ctx context.Context, opts ListVerifySegments) (segments []VerifySegment, err error) {
	asOfString := LimitedAsOfSystemTime(p.impl, time.Now(), opts.AsOfSystemTime, opts.AsOfSystemInterval)
	query, parameters := opts.getQueryAndParametersPostgres(asOfString)

	err = withRows(p.db.QueryContext(ctx, query, parameters...))(func(rows tagsql.Rows) error {
		for rows.Next() {
			var seg VerifySegment
			err := rows.Scan(
				&seg.StreamID,
				&seg.Position,

				&seg.CreatedAt,
				&seg.RepairedAt,

				&seg.RootPieceID,
				&seg.Redundancy,
				&seg.AliasPieces,
			)
			if err != nil {
				return Error.Wrap(err)
			}

			segments = append(segments, seg)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return segments, nil
}

// ListVerifySegments lists the segments in a specified stream.
func (t *TiDBAdapter) ListVerifySegments(ctx context.Context, opts ListVerifySegments) (segments []VerifySegment, err error) {
	asOfString := LimitedAsOfSystemTime(t.Implementation(), time.Now(), opts.AsOfSystemTime, opts.AsOfSystemInterval)
	query, parameters := opts.getTiDBQueryAndParameters(asOfString)

	err = withRows(t.db.QueryContext(ctx, query, parameters...))(func(rows tagsql.Rows) error {
		for rows.Next() {
			var seg VerifySegment
			err := rows.Scan(
				&seg.StreamID, &seg.Position,
				&seg.CreatedAt, &seg.RepairedAt,
				&seg.RootPieceID, &seg.Redundancy,
				&seg.AliasPieces,
			)
			if err != nil {
				return Error.Wrap(err)
			}
			segments = append(segments, seg)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return segments, nil
}

// ListVerifyBucketList represents a list of buckets.
type ListVerifyBucketList struct {
	Buckets []BucketLocation
}

// Add adds a (projectID, bucketName) to the list of buckets to be checked.
func (list *ListVerifyBucketList) Add(projectID uuid.UUID, bucketName BucketName) {
	list.Buckets = append(list.Buckets, BucketLocation{
		ProjectID:  projectID,
		BucketName: bucketName,
	})
}

// ListBucketStreamIDs contains arguments necessary for listing stream segments from bucket.
type ListBucketStreamIDs struct {
	Bucket BucketLocation
	Limit  int

	AsOfSystemInterval time.Duration
}

// ListBucketStreamIDs lists the streamIDs from a bucket.
func (db *DB) ListBucketStreamIDs(ctx context.Context, opts ListBucketStreamIDs, f func(ctx context.Context, streamIDs []uuid.UUID) error) (err error) {
	defer mon.Task()(&ctx)(&err)

	if opts.Limit <= 0 {
		return ErrInvalidRequest.New("invalid limit: %d", opts.Limit)
	}
	ListVerifyLimit.Ensure(&opts.Limit)

	for _, adapter := range db.adapters {
		if err := adapter.ListBucketStreamIDs(ctx, opts, f); err != nil {
			return Error.Wrap(err)
		}
	}

	return nil
}

// ListBucketStreamIDs lists the streamIDs from a bucket.
func (p *PostgresAdapter) ListBucketStreamIDs(ctx context.Context, opts ListBucketStreamIDs, process func(ctx context.Context, streamIDs []uuid.UUID) error) error {
	streamIDs := make([]uuid.UUID, 0, opts.Limit)

	// TODO this implementation is not efficient for large production buckets
	// but for now it won't be used in production
	err := withRows(p.db.QueryContext(ctx, `
		SELECT stream_id
		FROM objects
		`+p.impl.AsOfSystemInterval(opts.AsOfSystemInterval)+`
		WHERE
			 (project_id, bucket_name) = ($1::BYTEA, $2::BYTEA)
	`, opts.Bucket.ProjectID, []byte(opts.Bucket.BucketName),
	))(func(rows tagsql.Rows) error {
		for rows.Next() {
			var streamID uuid.UUID
			err := rows.Scan(&streamID)
			if err != nil {
				return Error.Wrap(err)
			}

			streamIDs = append(streamIDs, streamID)
			if len(streamIDs) >= opts.Limit {
				if err := process(ctx, streamIDs); err != nil {
					return Error.Wrap(err)
				}
				streamIDs = streamIDs[:0]
			}
		}
		return nil
	})
	if err != nil {
		return Error.Wrap(err)
	}

	if len(streamIDs) > 0 {
		if err := process(ctx, streamIDs); err != nil {
			return Error.Wrap(err)
		}
	}

	return nil
}

// ListBucketStreamIDs lists the streamIDs from a bucket.
func (t *TiDBAdapter) ListBucketStreamIDs(ctx context.Context, opts ListBucketStreamIDs, process func(ctx context.Context, streamIDs []uuid.UUID) error) error {
	streamIDs := make([]uuid.UUID, 0, opts.Limit)

	// TODO(tidb): this implementation is not efficient for large production buckets
	// but for now it won't be used in production
	err := withRows(t.db.QueryContext(ctx, `
		SELECT stream_id
		FROM objects
		`+t.Implementation().AsOfSystemIntervalBounded(opts.AsOfSystemInterval)+`
		WHERE (project_id, bucket_name) = (?, ?)
	`, opts.Bucket.ProjectID, []byte(opts.Bucket.BucketName),
	))(func(rows tagsql.Rows) error {
		for rows.Next() {
			var streamID uuid.UUID
			if err := rows.Scan(&streamID); err != nil {
				return Error.Wrap(err)
			}
			streamIDs = append(streamIDs, streamID)
			if len(streamIDs) >= opts.Limit {
				if err := process(ctx, streamIDs); err != nil {
					return Error.Wrap(err)
				}
				streamIDs = streamIDs[:0]
			}
		}
		return nil
	})
	if err != nil {
		return Error.Wrap(err)
	}
	if len(streamIDs) > 0 {
		if err := process(ctx, streamIDs); err != nil {
			return Error.Wrap(err)
		}
	}
	return nil
}
