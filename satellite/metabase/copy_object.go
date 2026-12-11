// Copyright (C) 2022 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"math/rand/v2"
	"time"

	"github.com/zeebo/errs"

	"storj.io/common/storj"
	"storj.io/common/uuid"
	"storj.io/storj/shared/dbutil/pgutil"
	"storj.io/storj/shared/s3event"
	"storj.io/storj/shared/tagsql"
)

type copyObjectAdapter interface {
	getSegmentsForCopy(ctx context.Context, object Object) (segments transposedSegmentList, err error)
	getObjectNonPendingExactVersion(ctx context.Context, opts FinishCopyObject) (_ Object, err error)
	finalizeSegmentsCopy(ctx context.Context, opts FinishCopyObject, newSegments transposedSegmentList) (err error)
	insertPendingCopyObject(ctx context.Context, opts FinishCopyObject, sourceObject Object, encryptedUserData EncryptedUserData) (newObject Object, err error)
	deleteObjectExactVersion(ctx context.Context, opts DeleteObjectExactVersion) (result DeleteObjectResult, err error)
}

type copyObjectTransactionAdapter interface {
	commitPendingCopyObject(ctx context.Context, object *Object, highestVersion Version) (err error)
	commitPendingCopyObject2(ctx context.Context, opts commitPendingCopyObject) (err error)
}

// BeginCopyObjectResult holds data needed to begin copy object.
type BeginCopyObjectResult BeginMoveCopyResults

// BeginCopyObject holds all data needed begin copy object method.
type BeginCopyObject struct {
	ObjectLocation
	Version        Version
	StreamIDSuffix StreamIDSuffix

	SegmentLimit int64

	// VerifyLimits holds a callback by which the caller can interrupt the copy
	// if it turns out the copy would exceed a limit.
	VerifyLimits func(encryptedObjectSize int64, nSegments int64) error
}

// BeginCopyObject collects all data needed to begin object copy procedure.
func (db *DB) BeginCopyObject(ctx context.Context, opts BeginCopyObject) (_ BeginCopyObjectResult, err error) {
	result, err := db.beginMoveCopyObject(ctx, opts.ObjectLocation, opts.Version, opts.StreamIDSuffix, opts.SegmentLimit, opts.VerifyLimits)
	if err != nil {
		return BeginCopyObjectResult{}, err
	}

	return BeginCopyObjectResult(result), nil
}

// errMissingSegments is the error of reading fewer segments than the object has.
var errMissingSegments = errs.Class("missing segments")

// FinishCopyObject holds all data needed to finish object copy.
type FinishCopyObject struct {
	ObjectStream
	NewBucket             BucketName
	NewEncryptedObjectKey ObjectKey
	NewStreamID           uuid.UUID

	// OverrideMetadata indicates whether the copied object's metadata should be entirely sourced
	// from NewEncryptedUserData, preventing any of the source object's metadata from being applied.
	// If false, only the provided EncryptedMetadataNonce and EncryptedMetadataEncryptedKey will be
	// used, and the rest of the metadata will come from the source object.
	OverrideMetadata     bool
	NewEncryptedUserData EncryptedUserData

	NewSegmentKeys []EncryptedKeyAndNonce

	// NewDisallowDelete indicates whether the user is allowed to delete an existing unversioned object.
	NewDisallowDelete bool

	// NewVersioned indicates that the object allows multiple versions.
	NewVersioned bool

	// Retention indicates retention settings of the object copy.
	Retention Retention
	// LegalHold indicates whether the object copy is under legal hold.
	LegalHold bool

	// VerifyLimits holds a callback by which the caller can interrupt the copy
	// if it turns out completing the copy would exceed a limit.
	// It will be called only once.
	VerifyLimits func(encryptedObjectSize int64, nSegments int64) error

	// IfNoneMatch is an optional field for conditional writes.
	IfNoneMatch IfNoneMatch
	// IfMatch makes the write conditional on the object's latest version.
	IfMatch IfMatch

	TransmitEvent bool
}

// NewLocation returns the new object location.
func (finishCopy FinishCopyObject) NewLocation() ObjectLocation {
	return ObjectLocation{
		ProjectID:  finishCopy.ProjectID,
		BucketName: finishCopy.NewBucket,
		ObjectKey:  finishCopy.NewEncryptedObjectKey,
	}
}

// conditional returns whether the copy is conditional on the destination's latest version.
func (finishCopy FinishCopyObject) conditional() bool {
	return finishCopy.IfNoneMatch.All() || !finishCopy.IfMatch.IsZero()
}

// Verify verifies metabase.FinishCopyObject data.
func (finishCopy FinishCopyObject) Verify() error {
	if err := finishCopy.ObjectStream.Verify(); err != nil {
		return err
	}

	switch {
	case len(finishCopy.NewBucket) == 0:
		return ErrInvalidRequest.New("NewBucket is missing")
	case finishCopy.NewStreamID.IsZero():
		return ErrInvalidRequest.New("NewStreamID is missing")
	case finishCopy.ObjectStream.StreamID == finishCopy.NewStreamID:
		return ErrInvalidRequest.New("StreamIDs are identical")
	case len(finishCopy.NewEncryptedObjectKey) == 0:
		return ErrInvalidRequest.New("NewEncryptedObjectKey is missing")
	}

	if finishCopy.OverrideMetadata {
		// check whether new metadata is valid
		err := finishCopy.NewEncryptedUserData.Verify()
		if err != nil {
			return err
		}
	} else {
		// otherwise check that we are setting reencrypted keys
		// TODO: this should validate against the database that it matches it
		switch {
		case len(finishCopy.NewEncryptedUserData.EncryptedMetadataNonce) == 0 && len(finishCopy.NewEncryptedUserData.EncryptedMetadataEncryptedKey) != 0:
			return ErrInvalidRequest.New("EncryptedMetadataNonce is missing")
		case len(finishCopy.NewEncryptedUserData.EncryptedMetadataEncryptedKey) == 0 && len(finishCopy.NewEncryptedUserData.EncryptedMetadataNonce) != 0:
			return ErrInvalidRequest.New("EncryptedMetadataEncryptedKey is missing")
		}
	}

	if !finishCopy.NewVersioned && (finishCopy.Retention.Enabled() || finishCopy.LegalHold) {
		return ErrObjectStatus.New(noLockOnUnversionedErrMsg)
	}

	if err := finishCopy.IfNoneMatch.Verify(); err != nil {
		return err
	}

	return ErrInvalidRequest.Wrap(finishCopy.Retention.Verify())
}

type transposedSegmentList struct {
	StreamID uuid.UUID

	Positions []int64

	CreatedAts  []time.Time // non-nillable
	RepairedAts []*time.Time
	ExpiresAts  []*time.Time

	RootPieceIDs       [][]byte
	EncryptedKeyNonces [][]byte
	EncryptedKeys      [][]byte

	EncryptedSizes []int32 // sizes of the whole segments (not pieces)
	// PlainSizes holds 0 for migrated objects.
	PlainSizes []int32
	// PlainOffsets holds 0 for a migrated object.
	PlainOffsets   []int64
	EncryptedETags [][]byte

	RedundancySchemes []int64

	InlineDatas [][]byte
	PiecesLists [][]byte

	Placements []storj.PlacementConstraint
}

func transposeSegments(segments []*Segment, convertPieces func(Pieces) ([]byte, error)) (transposedSegmentList, error) {
	if len(segments) == 0 {
		return transposedSegmentList{}, nil
	}
	var t transposedSegmentList
	t.StreamID = segments[0].StreamID

	t.Positions = make([]int64, len(segments))
	t.CreatedAts = make([]time.Time, len(segments))
	t.RepairedAts = make([]*time.Time, len(segments))
	t.ExpiresAts = make([]*time.Time, len(segments))
	t.RootPieceIDs = make([][]byte, len(segments))
	t.EncryptedKeyNonces = make([][]byte, len(segments))
	t.EncryptedKeys = make([][]byte, len(segments))
	t.EncryptedSizes = make([]int32, len(segments))
	t.PlainSizes = make([]int32, len(segments))
	t.PlainOffsets = make([]int64, len(segments))
	t.EncryptedETags = make([][]byte, len(segments))
	t.RedundancySchemes = make([]int64, len(segments))
	t.InlineDatas = make([][]byte, len(segments))
	t.PiecesLists = make([][]byte, len(segments))
	t.Placements = make([]storj.PlacementConstraint, len(segments))

	for i, segment := range segments {
		if t.StreamID != segment.StreamID {
			return t, Error.New("inconsistent segments")
		}

		t.Positions[i] = int64(segment.Position.Encode())
		t.CreatedAts[i] = segment.CreatedAt
		t.RepairedAts[i] = segment.RepairedAt
		t.ExpiresAts[i] = segment.ExpiresAt
		t.RootPieceIDs[i] = segment.RootPieceID.Bytes()
		t.EncryptedKeyNonces[i] = segment.EncryptedKeyNonce
		t.EncryptedKeys[i] = segment.EncryptedKey
		t.EncryptedSizes[i] = segment.EncryptedSize
		t.PlainSizes[i] = segment.PlainSize
		t.PlainOffsets[i] = segment.PlainOffset
		t.EncryptedETags[i] = segment.EncryptedETag
		redundancy, err := segment.Redundancy.EncodeInt64()
		if err != nil {
			return t, Error.New("unable to encode redundancy: %w", err)
		}
		t.RedundancySchemes[i] = redundancy
		t.InlineDatas[i] = segment.InlineData

		piecesData, err := convertPieces(segment.Pieces)
		if err != nil {
			return t, Error.New("unable to convert pieces")
		}

		t.PiecesLists[i] = piecesData
		t.Placements[i] = segment.Placement
	}

	return t, nil
}

// FinishCopyObject accepts new encryption keys for copied object and insert the corresponding new object ObjectKey and segments EncryptedKey.
// It returns the object at the destination location.
func (db *DB) FinishCopyObject(ctx context.Context, opts FinishCopyObject) (object Object, err error) {
	defer mon.Task()(&ctx)(&err)

	if err := opts.Verify(); err != nil {
		return Object{}, err
	}

	adapter := db.ChooseAdapter(opts.ProjectID)

	sourceObject, err := adapter.getObjectNonPendingExactVersion(ctx, opts)
	if err != nil {
		if ErrObjectNotFound.Has(err) {
			return Object{}, ErrObjectNotFound.New("source object not found")
		}
		return Object{}, err
	}
	if sourceObject.StreamID != opts.StreamID {
		return Object{}, ErrObjectNotFound.New("object was changed during copy")
	}
	if sourceObject.Status.IsDeleteMarker() {
		return Object{}, ErrMethodNotAllowed.New("copying delete marker is not allowed")
	}

	if opts.VerifyLimits != nil {
		err := opts.VerifyLimits(sourceObject.TotalEncryptedSize, int64(sourceObject.SegmentCount))
		if err != nil {
			return Object{}, err
		}
	}

	if int(sourceObject.SegmentCount) != len(opts.NewSegmentKeys) {
		return Object{}, ErrInvalidRequest.New("wrong number of segments keys received (received %d, need %d)", len(opts.NewSegmentKeys), sourceObject.SegmentCount)
	}

	if hook := db.config.TestingBeforeCopySegments; hook != nil {
		hook(sourceObject.ObjectStream)
	}

	newSegments, err := adapter.getSegmentsForCopy(ctx, sourceObject)
	if errMissingSegments.Has(err) {
		// Check whether the source changed, since an overwrite after reading it deletes its segments.
		current, getErr := adapter.getObjectNonPendingExactVersion(ctx, opts)
		if ErrObjectNotFound.Has(getErr) || (getErr == nil && current.StreamID != opts.StreamID) {
			return Object{}, ErrObjectNotFound.New("object was changed during copy")
		}
		err = errs.Combine(err, getErr)
	}
	if err != nil {
		return Object{}, Error.New("unable to copy object: %w", err)
	}

	if err = checkExpiresAtWithObjectLock(sourceObject, newSegments, opts.Retention, opts.LegalHold); err != nil {
		return Object{}, err
	}

	newSegments.EncryptedKeys = make([][]byte, len(opts.NewSegmentKeys))
	newSegments.EncryptedKeyNonces = make([][]byte, len(opts.NewSegmentKeys))
	for index, u := range opts.NewSegmentKeys {
		if int64(u.Position.Encode()) != newSegments.Positions[index] {
			return Object{}, Error.New("missing new segment keys for segment %d", newSegments.Positions[index])
		}
		newSegments.EncryptedKeys[index] = u.EncryptedKey
		newSegments.EncryptedKeyNonces[index] = u.EncryptedKeyNonce
	}

	var finalEncryptedUserData EncryptedUserData
	if opts.OverrideMetadata {
		finalEncryptedUserData = opts.NewEncryptedUserData
	} else {
		finalEncryptedUserData = sourceObject.EncryptedUserData
		finalEncryptedUserData.EncryptedMetadataEncryptedKey = opts.NewEncryptedUserData.EncryptedMetadataEncryptedKey
		finalEncryptedUserData.EncryptedMetadataNonce = opts.NewEncryptedUserData.EncryptedMetadataNonce
	}

	// TODO(optimize): inserting pending copy object and segments can be done as a single
	// batch write.
	//
	// TODO(optimize): move inserting encrypted user data into commit. This in some scenarios
	// can avoid some extra data moving (e.g. when the version needs to change).
	// this should also allow use to reuse `finalizeCommitObject` rather than having a separate commitPendingCopyObject.
	newObject, err := adapter.insertPendingCopyObject(ctx, opts, sourceObject, finalEncryptedUserData)
	if err != nil {
		return Object{}, err
	}
	newObject.StreamID = opts.NewStreamID
	newObject.BucketName = opts.NewBucket
	newObject.ObjectKey = opts.NewEncryptedObjectKey
	newObject.EncryptedUserData = finalEncryptedUserData
	newObject.Retention = opts.Retention
	newObject.LegalHold = opts.LegalHold
	newObject.Status = committedWhereVersioned(opts.NewVersioned)

	if err := adapter.finalizeSegmentsCopy(ctx, opts, newSegments); err != nil {
		_, errCleanup := adapter.deleteObjectExactVersion(ctx,
			DeleteObjectExactVersion{
				Version:        newObject.Version,
				ObjectLocation: newObject.Location(),
			})
		return Object{}, errors.Join(err, errCleanup)
	}

	var metrics commitMetrics
	var insertedObject Object

	mainAdapter := db.ChooseAdapter(opts.ProjectID)
	txBody := func(ctx context.Context, adapter TransactionAdapter) error {
		// Reset metrics in case the transaction is retried.
		metrics = commitMetrics{}
		insertedObject = newObject
		query, err := db.PrecommitQuery(ctx, PrecommitQuery{
			ObjectStream:   newObject.ObjectStream,
			Pending:        false, // the pending object is already created
			Unversioned:    !opts.NewVersioned,
			HighestVisible: opts.conditional(),
			Conditional:    opts.conditional(),
		}, adapter)
		if err != nil {
			return err
		}

		// We should only commit when an object already doesn't exist.
		if opts.IfNoneMatch.All() {
			if query.HighestVisible.IsCommitted() {
				return ErrFailedPrecondition.New("object already exists")
			}
		}

		if err := query.verifyIfMatch(opts.IfMatch); err != nil {
			return err
		}

		// When committing unversioned objects we need to delete any previous unversioned objects.
		if !opts.NewVersioned {
			if err := commonPrecommitDeleteUnversioned(ctx, adapter, query, &metrics, precommitDeleteUnversioned{
				DisallowDelete:     opts.NewDisallowDelete,
				BypassGovernance:   false,
				DeleteOnlySegments: false,
			}); err != nil {
				return err
			}
		}

		initial := insertedObject.ObjectStream
		insertedObject.Version = nextVersion(insertedObject.Version, query.HighestVersion, query.TimestampVersion, mainAdapter.Config().TestingTimestampVersioning)

		return adapter.commitPendingCopyObject2(ctx, commitPendingCopyObject{
			Initial: initial,
			Object:  &insertedObject,
		})
	}
	// A concurrent writer (e.g. another copy inserting its pending
	// object) can take the computed version between the precommit query and
	// the object write; retrying the transaction recomputes the version.
	err = retryVersionConflict(ctx, func(ctx context.Context) error {
		return mainAdapter.WithTx(ctx, TransactionOptions{
			TransactionTag: "finish-copy-object",
			TransmitEvent:  opts.TransmitEvent,
		}, txBody)
	})
	if err != nil {
		// The transaction was rolled back, so the pending object is still at
		// its initial version. insertedObject.Version may hold the computed
		// final version, which can belong to a concurrently committed object.
		_, errCleanup := adapter.deleteObjectExactVersion(ctx,
			DeleteObjectExactVersion{
				Version:        newObject.Version,
				ObjectLocation: newObject.Location(),
			})
		return Object{}, errors.Join(err, errCleanup)
	}

	metrics.submit()
	mon.Meter("finish_copy_object").Mark(1)

	return insertedObject, nil
}

func (p *PostgresAdapter) getSegmentsForCopy(ctx context.Context, sourceObject Object) (segments transposedSegmentList, err error) {
	segments.Positions = make([]int64, sourceObject.SegmentCount)

	segments.RootPieceIDs = make([][]byte, sourceObject.SegmentCount)

	segments.ExpiresAts = make([]*time.Time, sourceObject.SegmentCount)
	segments.EncryptedSizes = make([]int32, sourceObject.SegmentCount)
	segments.PlainSizes = make([]int32, sourceObject.SegmentCount)
	segments.PlainOffsets = make([]int64, sourceObject.SegmentCount)
	segments.InlineDatas = make([][]byte, sourceObject.SegmentCount)
	segments.Placements = make([]storj.PlacementConstraint, sourceObject.SegmentCount)
	segments.PiecesLists = make([][]byte, sourceObject.SegmentCount)

	segments.RedundancySchemes = make([]int64, sourceObject.SegmentCount)

	err = withRows(p.db.QueryContext(ctx, `
				SELECT
					position,
					expires_at,
					root_piece_id,
					encrypted_size, plain_offset, plain_size,
					redundancy,
					remote_alias_pieces,
					placement,
					inline_data
				FROM segments
				WHERE stream_id = $1
				ORDER BY position ASC
				LIMIT  $2
			`, sourceObject.StreamID, sourceObject.SegmentCount))(func(rows tagsql.Rows) error {
		index := 0
		for rows.Next() {
			err := rows.Scan(
				&segments.Positions[index],
				&segments.ExpiresAts[index],
				&segments.RootPieceIDs[index],
				&segments.EncryptedSizes[index], &segments.PlainOffsets[index], &segments.PlainSizes[index],
				&segments.RedundancySchemes[index],
				&segments.PiecesLists[index],
				&segments.Placements[index],
				&segments.InlineDatas[index],
			)
			if err != nil {
				return err
			}
			index++
		}

		if err := rows.Err(); err != nil {
			return err
		}

		if index != int(sourceObject.SegmentCount) {
			return errMissingSegments.New("could not load all of the segment information")
		}

		return nil
	})
	return segments, err
}

func (t *TiDBAdapter) getSegmentsForCopy(ctx context.Context, sourceObject Object) (segments transposedSegmentList, err error) {
	defer mon.Task()(&ctx)(&err)

	segments.Positions = make([]int64, sourceObject.SegmentCount)
	segments.RootPieceIDs = make([][]byte, sourceObject.SegmentCount)
	segments.ExpiresAts = make([]*time.Time, sourceObject.SegmentCount)
	segments.EncryptedSizes = make([]int32, sourceObject.SegmentCount)
	segments.PlainSizes = make([]int32, sourceObject.SegmentCount)
	segments.PlainOffsets = make([]int64, sourceObject.SegmentCount)
	segments.InlineDatas = make([][]byte, sourceObject.SegmentCount)
	segments.Placements = make([]storj.PlacementConstraint, sourceObject.SegmentCount)
	segments.PiecesLists = make([][]byte, sourceObject.SegmentCount)
	segments.RedundancySchemes = make([]int64, sourceObject.SegmentCount)

	err = withRows(t.db.QueryContext(ctx, `
		SELECT
			position, expires_at, root_piece_id,
			encrypted_size, plain_offset, plain_size,
			redundancy, remote_alias_pieces, placement, inline_data
		FROM segments
		WHERE stream_id = ?
		ORDER BY position ASC
		LIMIT ?
	`, sourceObject.StreamID, sourceObject.SegmentCount))(func(rows tagsql.Rows) error {
		index := 0
		for rows.Next() {
			err := rows.Scan(
				&segments.Positions[index],
				&segments.ExpiresAts[index],
				&segments.RootPieceIDs[index],
				&segments.EncryptedSizes[index], &segments.PlainOffsets[index], &segments.PlainSizes[index],
				&segments.RedundancySchemes[index],
				&segments.PiecesLists[index],
				&segments.Placements[index],
				&segments.InlineDatas[index],
			)
			if err != nil {
				return err
			}
			index++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if index != int(sourceObject.SegmentCount) {
			return errMissingSegments.New("could not load all of the segment information")
		}
		return nil
	})
	return segments, err
}

func (p *PostgresAdapter) finalizeSegmentsCopy(ctx context.Context, opts FinishCopyObject, newSegments transposedSegmentList) (err error) {
	_, err = p.db.ExecContext(ctx, `
			INSERT INTO segments (
				stream_id, position, expires_at,
				encrypted_key_nonce, encrypted_key,
				root_piece_id,
				redundancy,
				encrypted_size, plain_offset, plain_size,
				remote_alias_pieces, placement,
				inline_data
			) SELECT
				$1, UNNEST($2::INT8[]), UNNEST($3::timestamptz[]),
				UNNEST($4::BYTEA[]), UNNEST($5::BYTEA[]),
				UNNEST($6::BYTEA[]),
				UNNEST($7::INT8[]),
				UNNEST($8::INT4[]), UNNEST($9::INT8[]),	UNNEST($10::INT4[]),
				UNNEST($11::BYTEA[]), UNNEST($12::INT2[]),
				UNNEST($13::BYTEA[])
		`, opts.NewStreamID, pgutil.Int8Array(newSegments.Positions), pgutil.NullTimestampTZArray(newSegments.ExpiresAts),
		pgutil.ByteaArray(newSegments.EncryptedKeyNonces), pgutil.ByteaArray(newSegments.EncryptedKeys),
		pgutil.ByteaArray(newSegments.RootPieceIDs),
		pgutil.Int8Array(newSegments.RedundancySchemes),
		pgutil.Int4Array(newSegments.EncryptedSizes), pgutil.Int8Array(newSegments.PlainOffsets), pgutil.Int4Array(newSegments.PlainSizes),
		pgutil.ByteaArray(newSegments.PiecesLists), pgutil.PlacementConstraintArray(newSegments.Placements),
		pgutil.ByteaArray(newSegments.InlineDatas),
	)
	if err != nil {
		return Error.New("unable to copy segments: %w", err)
	}
	return nil
}

func (p *PostgresAdapter) insertPendingCopyObject(ctx context.Context, opts FinishCopyObject, sourceObject Object, encryptedUserData EncryptedUserData) (newObject Object, err error) {
	err = postgresRetryVersionConflict(ctx, func(ctx context.Context) (err error) {
		newObject, err = p.insertPendingCopyObjectOnce(ctx, opts, sourceObject, encryptedUserData)
		return err
	})
	return newObject, err
}

func (p *PostgresAdapter) insertPendingCopyObjectOnce(ctx context.Context, opts FinishCopyObject, sourceObject Object, encryptedUserData EncryptedUserData) (newObject Object, err error) {
	// TODO we need to handle metadata correctly (copy from original object or replace)

	zombieDeletionDeadline := time.Now().Add(defaultZombieDeletionCopyObjectPeriod)

	newObject = sourceObject

	// The version is computed from the location's versions, so the insert is ordered with the
	// other writes to the location.
	destination := ObjectLocation{ProjectID: opts.ProjectID, BucketName: opts.NewBucket, ObjectKey: opts.NewEncryptedObjectKey}
	err = p.queryLocked(ctx, destination, opts.conditional(), `
			INSERT INTO objects (
				project_id, bucket_name, object_key, version, stream_id,
				status, expires_at, segment_count,
				encryption,
				encrypted_metadata, encrypted_metadata_nonce, encrypted_metadata_encrypted_key, encrypted_etag,
				checksum,
				total_plain_size, total_encrypted_size, fixed_segment_size,
				zombie_deletion_deadline,
				retention_mode, retain_until
			) VALUES (
				$1, $2, $3,`+p.generateVersion()+`, $4,
				$5, $6, $7,
				$8,
				$9, $10, $11, $12,
				$13,
				$14, $15, $16,
				$17,
				$18, $19
			)
			RETURNING
				version, created_at`,
		[]any{
			opts.ProjectID, opts.NewBucket, opts.NewEncryptedObjectKey, opts.NewStreamID,
			Pending, sourceObject.ExpiresAt, sourceObject.SegmentCount,
			&sourceObject.Encryption,
			encryptedUserData.EncryptedMetadata, encryptedUserData.EncryptedMetadataNonce, encryptedUserData.EncryptedMetadataEncryptedKey, encryptedUserData.EncryptedETag,
			encryptedUserData.Checksum,
			sourceObject.TotalPlainSize, sourceObject.TotalEncryptedSize, sourceObject.FixedSegmentSize,
			&zombieDeletionDeadline,
			lockModeWrapper{retentionMode: &opts.Retention.Mode, legalHold: &opts.LegalHold},
			timeWrapper{&opts.Retention.RetainUntil},
		}, func(rows tagsql.Rows) error {
			if !rows.Next() {
				return sql.ErrNoRows
			}
			return rows.Scan(&newObject.Version, &newObject.CreatedAt)
		})
	if err != nil {
		return Object{}, Error.New("unable to copy object: %w", err)
	}

	return newObject, nil
}

func (t *TiDBAdapter) finalizeSegmentsCopy(ctx context.Context, opts FinishCopyObject, newSegments transposedSegmentList) (err error) {
	defer mon.Task()(&ctx)(&err)

	if len(newSegments.Positions) == 0 {
		return nil
	}

	cols := []string{
		"stream_id", "position", "expires_at",
		"encrypted_key_nonce", "encrypted_key",
		"root_piece_id",
		"redundancy",
		"encrypted_size", "plain_offset", "plain_size",
		"remote_alias_pieces", "placement",
		"inline_data",
	}

	for start, batch := range batched(newSegments.Positions, tidbMaxSegmentBatch) {
		args := make([]any, 0, len(batch)*len(cols))
		for j, p := range batch {
			i := start + j
			args = append(args,
				opts.NewStreamID, p, newSegments.ExpiresAts[i],
				newSegments.EncryptedKeyNonces[i], newSegments.EncryptedKeys[i],
				newSegments.RootPieceIDs[i],
				newSegments.RedundancySchemes[i],
				newSegments.EncryptedSizes[i], newSegments.PlainOffsets[i], newSegments.PlainSizes[i],
				newSegments.PiecesLists[i], newSegments.Placements[i],
				newSegments.InlineDatas[i],
			)
		}

		if _, err := t.db.ExecContext(ctx, tidbBatchInsertQuery("segments", cols, len(batch)), args...); err != nil {
			return Error.New("unable to copy segments: %w", err)
		}
	}
	return nil
}

func (t *TiDBAdapter) insertPendingCopyObject(ctx context.Context, opts FinishCopyObject, sourceObject Object, encryptedUserData EncryptedUserData) (newObject Object, err error) {
	defer mon.Task()(&ctx)(&err)

	zombieDeletionDeadline := time.Now().Add(defaultZombieDeletionCopyObjectPeriod)
	newObject = sourceObject
	// Compute created_at client-side to avoid a DB-assigned roundtrip.
	newObject.CreatedAt = time.Now().Truncate(time.Microsecond)

	insertSQL := `
		INSERT INTO objects (
			project_id, bucket_name, object_key, version, stream_id,
			status, expires_at, segment_count,
			created_at, encryption,
			encrypted_metadata, encrypted_metadata_nonce, encrypted_metadata_encrypted_key, encrypted_etag,
			checksum,
			total_plain_size, total_encrypted_size, fixed_segment_size,
			zombie_deletion_deadline,
			retention_mode, retain_until
		) VALUES (
			?, ?, ?, ?, ?,
			?, ?, ?,
			?, ?,
			?, ?, ?, ?,
			?,
			?, ?, ?,
			?,
			?, ?
		)`

	commonTail := []any{
		opts.NewStreamID,
		Pending, sourceObject.ExpiresAt, sourceObject.SegmentCount,
		newObject.CreatedAt, &sourceObject.Encryption,
		encryptedUserData.EncryptedMetadata, encryptedUserData.EncryptedMetadataNonce, encryptedUserData.EncryptedMetadataEncryptedKey, encryptedUserData.EncryptedETag,
		encryptedUserData.Checksum,
		sourceObject.TotalPlainSize, sourceObject.TotalEncryptedSize, sourceObject.FixedSegmentSize,
		&zombieDeletionDeadline,
		lockModeWrapper{retentionMode: &opts.Retention.Mode, legalHold: &opts.LegalHold},
		timeWrapper{&opts.Retention.RetainUntil},
	}

	// Insert the pending object with a random negative version, like
	// BeginObject does. The final version is assigned when the copy commits.
	// A positive pending version (highest+1 or a timestamp) would let a
	// concurrent unversioned commit at the same location skip this row: its
	// precommit locks only committed unversioned rows and its own highest row,
	// so both commits could succeed and leave two committed unversioned objects.
	err = tidbRetryVersionConflict(ctx, func(ctx context.Context) error {
		newObject.Version = Version(-1 - rand.Int64N(math.MaxInt64))
		args := append([]any{opts.ProjectID, opts.NewBucket, opts.NewEncryptedObjectKey, newObject.Version}, commonTail...)
		_, err := t.db.ExecContext(ctx, insertSQL, args...)
		return err
	})
	if err != nil {
		return Object{}, Error.New("unable to copy object: %w", err)
	}
	return newObject, nil
}

func (ptx *postgresTransactionAdapter) commitPendingCopyObject(ctx context.Context, object *Object, highestVersion Version) (err error) {
	if object.Version == highestVersion {
		_, err = ptx.tx.ExecContext(ctx, `
			UPDATE objects SET
				status = $6,
				zombie_deletion_deadline = NULL
			WHERE
				(project_id, bucket_name, object_key, version, stream_id) = ($1, $2, $3, $4, $5) AND
				status       = `+statusPending,
			object.ProjectID, object.BucketName, object.ObjectKey, object.Version, object.StreamID,
			object.Status,
		)
		if err != nil {
			return Error.New("unable to copy object: %w", err)
		}
		return nil
	}

	// When there was an insert during finish copy object we need to also update the version.
	if !ptx.postgresAdapter.config.TestingTimestampVersioning {
		oldVersion := object.Version
		object.Version = highestVersion + 1
		_, err = ptx.tx.ExecContext(ctx, `
				UPDATE objects SET
					status = $6,
					version = $7,
					zombie_deletion_deadline = NULL
				WHERE
					(project_id, bucket_name, object_key, version, stream_id) = ($1, $2, $3, $4, $5) AND
					status       = `+statusPending,
			object.ProjectID, object.BucketName, object.ObjectKey, oldVersion, object.StreamID,
			object.Status,
			object.Version,
		)
	} else {
		err = ptx.tx.QueryRowContext(ctx, `
				UPDATE objects SET
					status = $6,
					version = `+postgresGenerateTimestampVersion+`,
					zombie_deletion_deadline = NULL
				WHERE
					(project_id, bucket_name, object_key, version, stream_id) = ($1, $2, $3, $4, $5) AND
					status       = `+statusPending+`
				RETURNING version
			`,
			object.ProjectID, object.BucketName, object.ObjectKey, object.Version, object.StreamID,
			object.Status,
		).Scan(&object.Version)
	}
	if err != nil {
		return Error.New("unable to copy object: %w", err)
	}

	return nil
}

func (tx *tidbTransactionAdapter) commitPendingCopyObject(ctx context.Context, object *Object, highestVersion Version) (err error) {
	defer mon.Task()(&ctx)(&err)

	if tx.transmitEvent {
		// object.Version is rewritten below when it differs from highestVersion,
		// so emit the event on success once the final version is known.
		defer func() {
			if err == nil {
				tx.enqueueBucketEvent(BucketEvent{
					EventName:      s3event.ObjectCreatedCopy.Name(),
					ObjectStream:   object.ObjectStream,
					TotalPlainSize: object.TotalPlainSize,
				})
			}
		}()
	}

	if object.Version == highestVersion {
		_, err = tx.tx.ExecContext(ctx, `
			UPDATE objects SET
				status = ?,
				zombie_deletion_deadline = NULL
			WHERE
				(project_id, bucket_name, object_key, version, stream_id) = (?, ?, ?, ?, ?)
				AND status = `+statusPending,
			object.Status,
			object.ProjectID, object.BucketName, object.ObjectKey, object.Version, object.StreamID,
		)
		if err != nil {
			return Error.New("unable to copy object: %w", err)
		}
		return nil
	}

	if !tx.tidbAdapter.config.TestingTimestampVersioning {
		oldVersion := object.Version
		object.Version = highestVersion + 1
		_, err = tx.tx.ExecContext(ctx, `
			UPDATE objects SET
				status = ?,
				version = ?,
				zombie_deletion_deadline = NULL
			WHERE
				(project_id, bucket_name, object_key, version, stream_id) = (?, ?, ?, ?, ?)
				AND status = `+statusPending,
			object.Status,
			object.Version,
			object.ProjectID, object.BucketName, object.ObjectKey, oldVersion, object.StreamID,
		)
		if err != nil {
			return Error.New("unable to copy object: %w", err)
		}
		return nil
	}

	// timestamp versioning: compute the version client-side to avoid a SELECT round trip.
	oldVersion := object.Version
	object.Version = Version(time.Now().UnixMicro())
	_, err = tx.tx.ExecContext(ctx, `
		UPDATE objects SET
			status = ?,
			version = ?,
			zombie_deletion_deadline = NULL
		WHERE
			(project_id, bucket_name, object_key, version, stream_id) = (?, ?, ?, ?, ?)
			AND status = `+statusPending,
		object.Status,
		object.Version,
		object.ProjectID, object.BucketName, object.ObjectKey, oldVersion, object.StreamID,
	)
	if err != nil {
		return Error.New("unable to copy object: %w", err)
	}
	return nil
}

type commitPendingCopyObject struct {
	Initial ObjectStream
	Object  *Object
}

func (ptx *postgresTransactionAdapter) commitPendingCopyObject2(ctx context.Context, opts commitPendingCopyObject) (err error) {
	initial := opts.Initial
	object := opts.Object

	result, err := ptx.tx.ExecContext(ctx, `
		UPDATE objects SET
			version = $6,
			status = $7,
			zombie_deletion_deadline = NULL
		WHERE
			(project_id, bucket_name, object_key, version, stream_id) = ($1, $2, $3, $4, $5) AND
			status       = `+statusPending,
		initial.ProjectID, initial.BucketName, initial.ObjectKey, initial.Version, initial.StreamID,
		object.Version, object.Status,
	)
	if err != nil {
		return Error.New("failed to update object: %w", err)
	}
	if count, err := result.RowsAffected(); count != 1 || err != nil {
		// This may happen when:
		//
		// 1. user starts copy object
		// 2. user calls list pending objects
		// 3. user invokes commit or abort pending object
		// 4. the 1. copy object arrives here in commitPendingCopyObject2.
		return Error.New("failed to update object %#v (changed %d rows): %w", initial, count, err)
	}
	return nil
}

func (tx *tidbTransactionAdapter) commitPendingCopyObject2(ctx context.Context, opts commitPendingCopyObject) (err error) {
	defer mon.Task()(&ctx)(&err)

	initial := opts.Initial
	object := opts.Object

	if tx.transmitEvent {
		tx.enqueueBucketEvent(BucketEvent{
			EventName:      s3event.ObjectCreatedCopy.Name(),
			ObjectStream:   object.ObjectStream,
			TotalPlainSize: object.TotalPlainSize,
		})
	}

	result, err := tx.tx.ExecContext(ctx, `
		UPDATE objects SET
			version = ?,
			status = ?,
			zombie_deletion_deadline = NULL
		WHERE
			(project_id, bucket_name, object_key, version, stream_id) = (?, ?, ?, ?, ?)
			AND status = `+statusPending,
		object.Version, object.Status,
		initial.ProjectID, initial.BucketName, initial.ObjectKey, initial.Version, initial.StreamID,
	)
	if err != nil {
		return Error.New("failed to update object: %w", err)
	}
	if count, err := result.RowsAffected(); count != 1 || err != nil {
		// This may happen when:
		//
		// 1. user starts copy object
		// 2. user calls list pending objects
		// 3. user invokes commit or abort pending object
		// 4. the 1. copy object arrives here in commitPendingCopyObject2.
		return Error.New("failed to update object %#v (changed %d rows): %w", initial, count, err)
	}
	return nil
}

// getObjectNonPendingExactVersion returns object information for exact version.
//
// Note: this returns both committed objects and delete markers.
func (p *PostgresAdapter) getObjectNonPendingExactVersion(ctx context.Context, opts FinishCopyObject) (_ Object, err error) {
	defer mon.Task()(&ctx)(&err)

	object := Object{}
	err = p.db.QueryRowContext(ctx, `
		SELECT
			stream_id, status,
			created_at, expires_at,
			segment_count,
			encrypted_metadata_nonce, encrypted_metadata, encrypted_metadata_encrypted_key, encrypted_etag,
			checksum,
			total_plain_size, total_encrypted_size, fixed_segment_size,
			encryption
		FROM objects
		WHERE
			(project_id, bucket_name, object_key, version) = ($1, $2, $3, $4) AND
			status <> `+statusPending+` AND
			(expires_at IS NULL OR expires_at > now())`,
		opts.ProjectID, opts.BucketName, opts.ObjectKey, opts.Version).
		Scan(
			&object.StreamID, &object.Status,
			&object.CreatedAt, &object.ExpiresAt,
			&object.SegmentCount,
			&object.EncryptedMetadataNonce, &object.EncryptedMetadata, &object.EncryptedMetadataEncryptedKey, &object.EncryptedETag,
			&object.Checksum,
			&object.TotalPlainSize, &object.TotalEncryptedSize, &object.FixedSegmentSize,
			&object.Encryption,
		)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Object{}, ErrObjectNotFound.Wrap(Error.Wrap(err))
		}
		return Object{}, Error.New("unable to query object status: %w", err)
	}

	object.ProjectID = opts.ProjectID
	object.BucketName = opts.BucketName
	object.ObjectKey = opts.ObjectKey
	object.Version = opts.Version

	return object, nil
}

func (t *TiDBAdapter) getObjectNonPendingExactVersion(ctx context.Context, opts FinishCopyObject) (_ Object, err error) {
	defer mon.Task()(&ctx)(&err)

	object := Object{}
	err = t.db.QueryRowContext(ctx, `
		SELECT
			stream_id, status,
			created_at, expires_at,
			segment_count,
			encrypted_metadata_nonce, encrypted_metadata, encrypted_metadata_encrypted_key, encrypted_etag,
			checksum,
			total_plain_size, total_encrypted_size, fixed_segment_size,
			encryption
		FROM objects
		WHERE
			(project_id, bucket_name, object_key, version) = (?, ?, ?, ?)
			AND status <> `+statusPending+`
			AND (expires_at IS NULL OR expires_at > NOW(6))
	`, opts.ProjectID, opts.BucketName, opts.ObjectKey, opts.Version).Scan(
		&object.StreamID, &object.Status,
		&object.CreatedAt, &object.ExpiresAt,
		&object.SegmentCount,
		&object.EncryptedMetadataNonce, &object.EncryptedMetadata, &object.EncryptedMetadataEncryptedKey, &object.EncryptedETag,
		&object.Checksum,
		&object.TotalPlainSize, &object.TotalEncryptedSize, &object.FixedSegmentSize,
		&object.Encryption,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Object{}, ErrObjectNotFound.Wrap(Error.Wrap(err))
		}
		return Object{}, Error.New("unable to query object status: %w", err)
	}

	object.ProjectID = opts.ProjectID
	object.BucketName = opts.BucketName
	object.ObjectKey = opts.ObjectKey
	object.Version = opts.Version

	return object, nil
}
