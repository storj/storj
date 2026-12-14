// Copyright (C) 2020 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/zeebo/errs"

	"storj.io/common/uuid"
	"storj.io/storj/shared/dbutil/dx"
	"storj.io/storj/shared/dbutil/tidbutil"
	"storj.io/storj/shared/s3event"
)

const (
	deleteBatchSizeLimit = intLimitRange(50)
)

// DeleteAllBucketObjects contains arguments for deleting a whole bucket.
type DeleteAllBucketObjects struct {
	Bucket    BucketLocation
	BatchSize int

	MaxStaleness time.Duration

	TransmitEvent bool

	// ObjectLock controls whether objects protected by Object Lock are skipped.
	// When ObjectLock.Enabled is set, objects under Legal Hold or active
	// Compliance retention are never deleted, and objects under active
	// Governance retention are deleted only when BypassGovernance is set.
	// Protected objects are left in place, so the bucket may not be empty
	// afterwards.
	ObjectLock ObjectLockDeleteOptions

	// OnObjectsDeleted is called per batch with object info for deleted objects in that batch.
	// When nil, object info is not collected.
	OnObjectsDeleted func([]DeleteObjectsInfo)
}

// DeleteAllBucketObjects deletes all objects in the specified bucket.
// Deletion performs in batches, so in case of error while processing,
// this method will return the number of objects deleted to the moment
// when an error occurs.
func (db *DB) DeleteAllBucketObjects(ctx context.Context, opts DeleteAllBucketObjects) (deletedObjects int64, err error) {
	defer mon.Task()(&ctx)(&err)

	if err := opts.Bucket.Verify(); err != nil {
		return 0, err
	}

	deleteBatchSizeLimit.Ensure(&opts.BatchSize)

	deletedBatchObjectCount, deletedBatchSegmentCount, err := db.ChooseAdapter(opts.Bucket.ProjectID).DeleteAllBucketObjects(ctx, opts)
	mon.Meter("object_delete").Mark64(deletedBatchObjectCount)
	mon.Meter("segment_delete").Mark64(deletedBatchSegmentCount)

	return deletedBatchObjectCount, err
}

// objectLockDeletableCondition returns an SQL condition matching objects that
// may be deleted according to their Object Lock settings. It mirrors the
// condition used by DeleteObjectExactVersion: Legal Hold and active
// Compliance retention always protect an object, while active Governance
// retention protects it unless bypassGovernance evaluates to true.
//
// The placeholders appear in the order now, bypassGovernance, now, which
// matters for positional placeholders.
func objectLockDeletableCondition(bypassGovernance, now string) string {
	return `CASE
		WHEN status = ` + statusPending + ` THEN TRUE
		WHEN COALESCE(retention_mode, ` + retentionModeNone + `) = 0 THEN TRUE
		WHEN retention_mode & ` + retentionModeLegalHold + ` != 0 THEN FALSE
		WHEN retain_until IS NULL THEN FALSE -- invalid
		ELSE CASE retention_mode
			WHEN ` + retentionModeCompliance + ` THEN retain_until <= ` + now + `
			WHEN ` + retentionModeGovernance + ` THEN ` + bypassGovernance + ` OR retain_until <= ` + now + `
			ELSE FALSE -- invalid
		END
	END`
}

const (
	postgresDeleteCTE = `
		WITH deleted_objects AS (
			DELETE FROM objects
			WHERE (project_id, bucket_name) = ($1, $2) AND
				stream_id IN (
					SELECT stream_id FROM objects
					WHERE (project_id, bucket_name) = ($1, $2)
					LIMIT $3
				)
			RETURNING stream_id, version, status, created_at, total_encrypted_size, segment_count
		), deleted_segments AS (
			DELETE FROM segments
			WHERE segments.stream_id IN (SELECT deleted_objects.stream_id FROM deleted_objects)
			RETURNING segments.stream_id
		)`
	cockroachDeleteCTE = `
		WITH deleted_objects AS (
			DELETE FROM objects
			WHERE (project_id, bucket_name) = ($1, $2)
			LIMIT $3
			RETURNING stream_id, version, status, created_at, total_encrypted_size, segment_count
		), deleted_segments AS (
			DELETE FROM segments
			WHERE segments.stream_id IN (SELECT deleted_objects.stream_id FROM deleted_objects)
			RETURNING segments.stream_id
		)`
)

// The Object Lock variants skip protected objects. Since protected objects are
// never deleted, every batch continues after the cursor ($6, $7), the
// (object_key, version) of the last object deleted, instead of scanning past
// the protected objects again.
var (
	postgresDeleteObjectLockCTE = `
		WITH deleted_objects AS (
			DELETE FROM objects
			WHERE (project_id, bucket_name) = ($1, $2) AND
				stream_id IN (
					SELECT stream_id FROM objects
					WHERE (project_id, bucket_name) = ($1, $2)
						AND (project_id, bucket_name, object_key, version) > ($1, $2, $6, $7)
						AND ` + objectLockDeletableCondition("$4", "$5") + `
					ORDER BY project_id, bucket_name, object_key, version
					LIMIT $3
				)
				AND ` + objectLockDeletableCondition("$4", "$5") + `
			RETURNING object_key, version, stream_id, status, created_at, total_encrypted_size, segment_count
		), deleted_segments AS (
			DELETE FROM segments
			WHERE segments.stream_id IN (SELECT deleted_objects.stream_id FROM deleted_objects)
			RETURNING segments.stream_id
		)`
	cockroachDeleteObjectLockCTE = `
		WITH deleted_objects AS (
			DELETE FROM objects
			WHERE (project_id, bucket_name) = ($1, $2)
				AND (project_id, bucket_name, object_key, version) > ($1, $2, $6, $7)
				AND ` + objectLockDeletableCondition("$4", "$5") + `
			ORDER BY project_id, bucket_name, object_key, version
			LIMIT $3
			RETURNING object_key, version, stream_id, status, created_at, total_encrypted_size, segment_count
		), deleted_segments AS (
			DELETE FROM segments
			WHERE segments.stream_id IN (SELECT deleted_objects.stream_id FROM deleted_objects)
			RETURNING segments.stream_id
		)`
)

// DeleteAllBucketObjects deletes objects in the specified bucket in batches of opts.BatchSize number of objects.
func (p *PostgresAdapter) DeleteAllBucketObjects(ctx context.Context, opts DeleteAllBucketObjects) (totalDeletedObjects, totalDeletedSegments int64, err error) {
	defer mon.Task()(&ctx)(&err)
	if opts.ObjectLock.Enabled {
		return tagsqlDeleteAllBucketObjectsWithObjectLock(ctx, p, opts, postgresDeleteObjectLockCTE)
	}
	return tagsqlDeleteAllBucketObjects(ctx, p, opts, postgresDeleteCTE)
}

// DeleteAllBucketObjects deletes objects in the specified bucket in batches of opts.BatchSize number of objects.
func (c *CockroachAdapter) DeleteAllBucketObjects(ctx context.Context, opts DeleteAllBucketObjects) (totalDeletedObjects, totalDeletedSegments int64, err error) {
	defer mon.Task()(&ctx)(&err)
	if opts.ObjectLock.Enabled {
		return tagsqlDeleteAllBucketObjectsWithObjectLock(ctx, c, opts, cockroachDeleteObjectLockCTE)
	}
	return tagsqlDeleteAllBucketObjects(ctx, c, opts, cockroachDeleteCTE)
}

// tagsqlDeleteAllBucketObjectsWithObjectLock deletes the objects in the bucket
// that aren't protected by Object Lock. Every batch continues after the last
// deleted object, so protected objects are scanned only once.
func tagsqlDeleteAllBucketObjectsWithObjectLock(ctx context.Context, db tagsqlAdapter, opts DeleteAllBucketObjects,
	deleteCTE string,
) (totalDeletedObjects, totalDeletedSegments int64, err error) {
	now := time.Now().Truncate(time.Microsecond)

	cursorKey := ObjectKey("")
	cursorVersion := Version(math.MinInt64)

	deleteBatch := func(ctx context.Context) (deletedObjects, deletedSegments int64, objectsInfo []DeleteObjectsInfo, err error) {
		defer mon.Task()(&ctx)(&err)

		rows, err := db.UnderlyingDB().QueryContext(ctx,
			deleteCTE+` SELECT object_key, version, stream_id, status, created_at, total_encrypted_size, segment_count FROM deleted_objects`,
			opts.Bucket.ProjectID, opts.Bucket.BucketName, opts.BatchSize,
			opts.ObjectLock.BypassGovernance, now,
			cursorKey, cursorVersion)
		if err != nil {
			return 0, 0, nil, Error.Wrap(err)
		}
		defer func() { err = errs.Combine(err, rows.Close()) }()

		for rows.Next() {
			var objectKey ObjectKey
			var version Version
			var streamID uuid.UUID
			var status int
			var createdAt time.Time
			var totalEncryptedSize int64
			var segmentCount int64
			if err := rows.Scan(&objectKey, &version, &streamID, &status, &createdAt, &totalEncryptedSize, &segmentCount); err != nil {
				return 0, 0, nil, Error.Wrap(err)
			}

			deletedObjects++
			deletedSegments += segmentCount

			// Byte-wise string comparison matches the bytea ordering.
			if objectKey > cursorKey || (objectKey == cursorKey && version > cursorVersion) {
				cursorKey, cursorVersion = objectKey, version
			}

			if opts.OnObjectsDeleted != nil {
				objectsInfo = append(objectsInfo, DeleteObjectsInfo{
					StreamVersionID:    NewStreamVersionID(version, streamID),
					Status:             ObjectStatus(status),
					CreatedAt:          createdAt,
					TotalEncryptedSize: totalEncryptedSize,
				})
			}
		}
		return deletedObjects, deletedSegments, objectsInfo, Error.Wrap(rows.Err())
	}

	for {
		deletedObjects, deletedSegments, batchObjectsInfo, err := deleteBatch(ctx)
		if err != nil {
			return totalDeletedObjects, totalDeletedSegments, err
		}

		totalDeletedObjects += deletedObjects
		totalDeletedSegments += deletedSegments

		if opts.OnObjectsDeleted != nil && len(batchObjectsInfo) > 0 {
			opts.OnObjectsDeleted(batchObjectsInfo)
		}

		if deletedObjects == 0 {
			return totalDeletedObjects, totalDeletedSegments, nil
		}
	}
}

func tagsqlDeleteAllBucketObjects(ctx context.Context, db tagsqlAdapter, opts DeleteAllBucketObjects,
	deleteCTE string,
) (totalDeletedObjects, totalDeletedSegments int64, err error) {
	deleteBatch := func(ctx context.Context) (deletedObjects, deletedSegments int64, objectsInfo []DeleteObjectsInfo, err error) {
		defer mon.Task()(&ctx)(&err)

		if opts.OnObjectsDeleted != nil {
			rows, err := db.UnderlyingDB().QueryContext(ctx,
				deleteCTE+` SELECT stream_id, version, status, created_at, total_encrypted_size, segment_count FROM deleted_objects`,
				opts.Bucket.ProjectID, opts.Bucket.BucketName, opts.BatchSize)
			if err != nil {
				return 0, 0, nil, Error.Wrap(err)
			}
			defer func() { err = errs.Combine(err, rows.Close()) }()

			for rows.Next() {
				var streamID uuid.UUID
				var version Version
				var status int
				var createdAt time.Time
				var totalEncryptedSize int64
				var segmentCount int64
				if err := rows.Scan(&streamID, &version, &status, &createdAt, &totalEncryptedSize, &segmentCount); err != nil {
					return 0, 0, nil, Error.Wrap(err)
				}

				deletedObjects++
				deletedSegments += segmentCount

				objectsInfo = append(objectsInfo, DeleteObjectsInfo{
					StreamVersionID:    NewStreamVersionID(version, streamID),
					Status:             ObjectStatus(status),
					CreatedAt:          createdAt,
					TotalEncryptedSize: totalEncryptedSize,
				})
			}
			return deletedObjects, deletedSegments, objectsInfo, Error.Wrap(rows.Err())
		}

		err = db.UnderlyingDB().QueryRowContext(ctx,
			deleteCTE+` SELECT COUNT(1), COALESCE(SUM(segment_count), 0) FROM deleted_objects`,
			opts.Bucket.ProjectID, opts.Bucket.BucketName, opts.BatchSize).Scan(&deletedObjects, &deletedSegments)
		return deletedObjects, deletedSegments, nil, Error.Wrap(err)
	}

	for {
		deletedObjects, deletedSegments, batchObjectsInfo, err := deleteBatch(ctx)
		if err != nil {
			return totalDeletedObjects, totalDeletedSegments, err
		}

		totalDeletedObjects += deletedObjects
		totalDeletedSegments += deletedSegments

		if opts.OnObjectsDeleted != nil && len(batchObjectsInfo) > 0 {
			opts.OnObjectsDeleted(batchObjectsInfo)
		}

		if deletedObjects == 0 {
			return totalDeletedObjects, totalDeletedSegments, nil
		}
	}
}

// DeleteAllBucketObjects deletes objects in the specified bucket in batches of opts.BatchSize number of objects.
func (t *TiDBAdapter) DeleteAllBucketObjects(ctx context.Context, opts DeleteAllBucketObjects) (totalDeletedObjects, totalDeletedSegments int64, err error) {
	defer mon.Task()(&ctx)(&err)

	// Limit based on how much TiDB can roughly handle in a single DELETE statement.
	batchSize := min(opts.BatchSize, tidbMaxSegmentBatch)

	// With Object Lock, protected objects are skipped. Since they are never
	// deleted, every batch continues after the last deleted object instead of
	// scanning past the protected objects again.
	//
	// The cursor uses scalar comparisons, which TiDB plans as a precise range
	// on the clustered primary key (see boundaryTiDB in list_objects.go).
	where := `(project_id, bucket_name) = (?, ?)`
	orderBy := "object_key"
	now := time.Now().Truncate(time.Microsecond)
	cursorKey := ObjectKey("")
	cursorVersion := Version(math.MinInt64)
	if opts.ObjectLock.Enabled {
		where = `project_id = ? AND bucket_name = ?
				AND (object_key > ? OR (object_key = ? AND version > ?))
				AND ` + objectLockDeletableCondition("?", "?")
		orderBy = "object_key, version"
	}

	deleteBatch := func(ctx context.Context) (deletedObjects, deletedSegments int64, objectsInfo []DeleteObjectsInfo, err error) {
		defer mon.Task()(&ctx)(&err)

		var lastKey ObjectKey
		var lastVersion Version

		err = tidbutil.WithTx(ctx, t.db, func(ctx context.Context, tx *tidbutil.Tx) error {
			// reset on retry
			deletedObjects = 0
			deletedSegments = 0
			objectsInfo = nil
			lastKey, lastVersion = "", 0

			selectArgs := []any{opts.Bucket.ProjectID, opts.Bucket.BucketName}
			if opts.ObjectLock.Enabled {
				// Positional placeholders: the cursor, then now, bypassGovernance, now.
				selectArgs = append(selectArgs,
					[]byte(cursorKey), []byte(cursorKey), int64(cursorVersion),
					now, opts.ObjectLock.BypassGovernance, now)
			}
			selectArgs = append(selectArgs, batchSize)

			type rec struct {
				streamID       uuid.UUID
				objectKey      ObjectKey
				version        Version
				totalPlainSize int64
			}
			var streamIDs [][]byte
			var keys []rec
			err := dx.WithRows(tx.QueryContext(ctx, `
				SELECT stream_id, object_key, version, status, segment_count, created_at, total_encrypted_size, total_plain_size
				FROM objects
				WHERE `+where+`
				ORDER BY `+orderBy+`
				LIMIT ?
				FOR UPDATE
			`, selectArgs...))(func(rows dx.Rows) error {
				for rows.Next() {
					var streamID uuid.UUID
					var objectKey ObjectKey
					var version Version
					var status int
					var segmentCount int64
					var createdAt time.Time
					var totalEncryptedSize int64
					var totalPlainSize int64
					if err := rows.Scan(&streamID, &objectKey, &version, &status, &segmentCount, &createdAt, &totalEncryptedSize, &totalPlainSize); err != nil {
						return Error.Wrap(err)
					}
					deletedObjects++
					deletedSegments += segmentCount
					streamIDs = append(streamIDs, streamID.Bytes())
					keys = append(keys, rec{
						streamID:       streamID,
						objectKey:      objectKey,
						version:        version,
						totalPlainSize: totalPlainSize,
					})
					if opts.OnObjectsDeleted != nil {
						objectsInfo = append(objectsInfo, DeleteObjectsInfo{
							StreamVersionID:    NewStreamVersionID(version, streamID),
							Status:             ObjectStatus(status),
							CreatedAt:          createdAt,
							TotalEncryptedSize: totalEncryptedSize,
						})
					}
				}
				return nil
			})
			if err != nil {
				return Error.Wrap(err)
			}

			if len(keys) == 0 {
				return nil
			}

			// The rows are ordered by (object_key, version).
			lastKey, lastVersion = keys[len(keys)-1].objectKey, keys[len(keys)-1].version

			query := `DELETE FROM objects WHERE (project_id, bucket_name, object_key, version) IN (` +
				strings.Repeat("(?,?,?,?),", len(keys)-1) + `(?,?,?,?));` +
				`DELETE FROM segments WHERE stream_id IN (` + tidbPlaceholders(len(streamIDs)) + `)`
			args := make([]any, 0, len(keys)*4+len(streamIDs))
			for _, k := range keys {
				args = append(args, opts.Bucket.ProjectID, opts.Bucket.BucketName, []byte(k.objectKey), int64(k.version))
			}
			for _, sid := range streamIDs {
				args = append(args, sid)
			}
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return Error.Wrap(err)
			}

			if opts.TransmitEvent {
				events := make([]BucketEvent, 0, len(keys))
				for _, k := range keys {
					events = append(events, BucketEvent{
						EventName: s3event.ObjectRemovedDelete.Name(),
						ObjectStream: ObjectStream{
							ProjectID:  opts.Bucket.ProjectID,
							BucketName: opts.Bucket.BucketName,
							ObjectKey:  k.objectKey,
							Version:    k.version,
							StreamID:   k.streamID,
						},
						TotalPlainSize: k.totalPlainSize,
					})
				}
				tidbEnqueueBucketEvent(tx, events...)
			}

			return nil
		})
		if err != nil {
			return 0, 0, nil, err
		}
		if deletedObjects > 0 {
			cursorKey, cursorVersion = lastKey, lastVersion
		}
		return deletedObjects, deletedSegments, objectsInfo, nil
	}

	for {
		deletedObjects, deletedSegments, batchObjectsInfo, err := deleteBatch(ctx)
		if err != nil {
			return totalDeletedObjects, totalDeletedSegments, err
		}

		totalDeletedObjects += deletedObjects
		totalDeletedSegments += deletedSegments

		if opts.OnObjectsDeleted != nil && len(batchObjectsInfo) > 0 {
			opts.OnObjectsDeleted(batchObjectsInfo)
		}

		if deletedObjects == 0 {
			return totalDeletedObjects, totalDeletedSegments, nil
		}
	}
}
