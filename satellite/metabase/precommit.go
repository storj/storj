// Copyright (C) 2023 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"storj.io/common/storj"
	"storj.io/common/uuid"
	"storj.io/storj/shared/dbutil/dx"
	"storj.io/storj/shared/tagsql"
)

type precommitTransactionAdapter interface {
	precommitQuery(ctx context.Context, params PrecommitQuery) (*PrecommitInfo, error)
}

type commitMetrics struct {
	// DeletedObjectCount returns how many objects were deleted.
	DeletedObjectCount int
	// DeletedSegmentCount returns how many segments were deleted.
	DeletedSegmentCount int
}

func (r *commitMetrics) submit() {
	mon.Meter("object_delete").Mark(r.DeletedObjectCount)
	mon.Meter("segment_delete").Mark(r.DeletedSegmentCount)
}

// ExcludeFromPending contains fields to exclude from the pending object.
type ExcludeFromPending struct {
	// ExpiresAt indicates whether the expires_at field should be excluded from read
	// We want to exclude it during object commit where we know expiration value but
	// don't want to exclude it for copy/move operations.
	ExpiresAt bool
	// EncryptedUserData indicates whether encrypted user data fields should be excluded from read.
	// We want to exclude it during object commit when data is provided explicitly but
	// don't want to exclude it for copy/move operations.
	EncryptedUserData bool
}

// PrecommitQuery is used for querying precommit info.
type PrecommitQuery struct {
	ObjectStream
	// Pending returns the pending object and segments at the location. Precommit returns an error when it does not exist.
	Pending bool
	// ExcludeFromPending contains fields to exclude from the pending object.
	ExcludeFromPending ExcludeFromPending
	// Unversioned returns the unversioned object at the location.
	Unversioned bool
	// FullUnversioned returns all properties of the unversioned object at the location.
	FullUnversioned bool
	// HighestVisible returns the highest committed object or delete marker at the location that
	// hasn't expired.
	HighestVisible bool
	// AlsoLock are other locations that the transaction writes to, besides the location of
	// ObjectStream, which are locked with it on databases that lock locations.
	AlsoLock []ObjectLocation
	// ExcludeHighestVersion skips the highest version, for an operation that doesn't add one.
	ExcludeHighestVersion bool
	// Conditional is whether the operation is conditional on the object's latest version
	// (If-Match or If-None-Match), which needs to read the version that's latest when the
	// operation commits.
	Conditional bool
}

// PrecommitInfo is the information necessary for committing objects.
type PrecommitInfo struct {
	ObjectStream

	// TimestampVersion is used for timestamp versioning.
	//
	// This is used when timestamp versioning is enabled and we need to change version.
	// We request it from the database to have a consistent source of time.
	TimestampVersion Version
	// HighestVersion is the highest object version in the database.
	//
	// This is needed to determine whether the current pending object is the
	// latest and we can avoid changing the primary key. If it's not the newest
	// we can use it to generate the new version, when not using timestamp versioning.
	HighestVersion Version
	// Pending contains all the fields for the object to be committed.
	// This is used to reinsert the object when primary key cannot be changed.
	//
	// Encrypted fields are also necessary to verify when updating encrypted metadata.
	//
	// TODO: the amount of data transferred can probably reduced by doing a conditional
	// query.
	Pending *PrecommitPendingObject
	// Segments contains all the segments for the given object.
	Segments []PrecommitSegment
	// HighestVisible returns the status of the highest version that's either committed
	// or a delete marker.
	//
	// This is used to handle "IfNoneMatch" query. We need to know whether
	// the we consider the object to exist or not.
	HighestVisible ObjectStatus
	// HighestVisibleStreamID identifies the highest version that's either
	// committed or a delete marker, which IfMatch.StreamID is checked against.
	// It's zero when there's no such version.
	HighestVisibleStreamID uuid.UUID
	// Unversioned is the unversioned object at the given location. It is
	// returned when params.Unversioned or params.FullUnversioned is true.
	//
	// This is used to delete the previous unversioned object at the location,
	// which ensures that there's only one unversioned object at a given location.
	Unversioned *PrecommitUnversionedObject

	// FullUnversioned is the unversioned object at the given location.
	// It is returned when params.FullUnversioned is true.
	FullUnversioned *RawObject
}

// verifyIfMatch checks the condition of a write or deletion against the object's highest version
// that's committed or a delete marker, which the query returns with HighestVisible.
func (info *PrecommitInfo) verifyIfMatch(ifMatch IfMatch) error {
	switch {
	case ifMatch.IsZero():
		return nil
	case !info.HighestVisible.IsCommitted():
		return ErrObjectNotFound.New("object doesn't exist")
	case !ifMatch.StreamID.IsZero() && info.HighestVisibleStreamID != ifMatch.StreamID:
		return ErrFailedPrecondition.New("object's latest version isn't the expected one")
	}
	return nil
}

// PrecommitUnversionedObject is information necessary to delete unversioned object
// at a given location.
type PrecommitUnversionedObject struct {
	Version            Version
	StreamID           uuid.UUID
	RetentionMode      RetentionMode
	RetainUntil        sql.NullTime
	CreatedAt          time.Time
	Status             ObjectStatus
	TotalEncryptedSize int64
}

// PrecommitUnversionedObjectFromObject creates a unversioned object from raw object.
func PrecommitUnversionedObjectFromObject(obj *RawObject) *PrecommitUnversionedObject {
	return &PrecommitUnversionedObject{
		Version:  obj.Version,
		StreamID: obj.StreamID,
		RetentionMode: RetentionMode{
			Mode:      obj.Retention.Mode,
			LegalHold: obj.LegalHold,
		},
		RetainUntil: sql.NullTime{
			Time:  obj.Retention.RetainUntil,
			Valid: !obj.Retention.RetainUntil.IsZero(),
		},
		CreatedAt:          obj.CreatedAt,
		Status:             obj.Status,
		TotalEncryptedSize: obj.TotalEncryptedSize,
	}
}

// PrecommitPendingObject is information about the object to be committed.
type PrecommitPendingObject struct {
	CreatedAt                     time.Time
	ExpiresAt                     *time.Time
	EncryptedMetadata             []byte
	EncryptedMetadataNonce        []byte
	EncryptedMetadataEncryptedKey []byte
	EncryptedETag                 []byte
	Checksum                      Checksum
	Encryption                    storj.EncryptionParameters
	RetentionMode                 RetentionMode
	RetainUntil                   sql.NullTime
}

// PrecommitQuery queries all information about the object so it can be committed.
func (db *DB) PrecommitQuery(ctx context.Context, opts PrecommitQuery, adapter precommitTransactionAdapter) (result *PrecommitInfo, err error) {
	return precommitQuery(ctx, opts, adapter)
}

func precommitQuery(ctx context.Context, opts PrecommitQuery, adapter precommitTransactionAdapter) (result *PrecommitInfo, err error) {
	defer mon.Task()(&ctx)(&err)

	if err := opts.ObjectStream.Verify(); err != nil {
		return nil, Error.Wrap(err)
	}

	return adapter.precommitQuery(ctx, opts)
}

// precommitDialect is how an adapter's SQL differs in the precommit query.
type precommitDialect struct {
	// param returns the placeholder of the i-th argument of a statement, counting from 1.
	param func(i int) string
	// forUpdate locks the rows that the queries read, where the location's lock isn't enough.
	forUpdate string
	// now is the current time, rather than when the transaction began, before it waited for the
	// location's lock.
	now string
}

func (d precommitDialect) params(n int) string {
	var sb strings.Builder
	for i := 1; i <= n; i++ {
		if i > 1 {
			sb.WriteString(", ")
		}
		sb.WriteString(d.param(i))
	}
	return sb.String()
}

var postgresPrecommitDialect = precommitDialect{
	param: func(i int) string { return "$" + strconv.Itoa(i) },
	now:   "clock_timestamp()",
}

// tidbPrecommitDialect locks the rows that the queries read. Locking the highest version serializes
// commits to a location: without it two transactions can read the same highest version, both
// derive the same next version, and the second fails at COMMIT with a duplicate primary key, which
// isn't retried. TiDB's pessimistic transactions take no gap locks, so this doesn't serialize
// commits to a location without rows, which the location lock does (see precommitLead).
var tidbPrecommitDialect = precommitDialect{
	param:     func(int) string { return "?" },
	forUpdate: "FOR UPDATE",
	now:       "NOW(6)",
}

// precommitLead returns the queries that take the locks of the locations and the database
// timestamp, which run first. The queries are sent as one batch (see dx.Do), so the first makes the
// following statements read what the transactions that held the locks before committed. The
// timestamp is the transaction's start, which waiting for the locks doesn't change.
func (ptx *postgresTransactionAdapter) precommitLead(opts PrecommitQuery, info *PrecommitInfo) []dx.Query {
	query := dx.Query{
		Statement: "SELECT " + postgresGenerateTimestampVersion,
		Do:        dx.ScanRow(&info.TimestampVersion),
	}
	if ptx.postgresAdapter.locksLocations() {
		locs := append([]ObjectLocation{opts.ObjectStream.Location()}, opts.AlsoLock...)
		exclusive := opts.Conditional || opts.Unversioned || opts.FullUnversioned
		from, lockArgs := postgresLockLocationsFrom(locationLockKeys(locs...), exclusive)
		query.Statement += from
		query.Args = lockArgs
	}
	return []dx.Query{query}
}

// precommitLead returns the queries that take the locks of the locations and the database
// timestamp, which run first. Every write locks the location, as the locks of the rows that it
// reads don't serialize it with other writes: a new upload's pending object can become the highest
// version between the reads of two commits, so that they lock different rows, and two commits to a
// location without a committed object lock no row at all.
func (tx *tidbTransactionAdapter) precommitLead(opts PrecommitQuery, info *PrecommitInfo) []dx.Query {
	return []dx.Query{
		tidbLockLocationsQuery(append([]ObjectLocation{opts.ObjectStream.Location()}, opts.AlsoLock...)),
		{Statement: `SELECT ` + tidbGenerateTimestampVersion, Do: dx.ScanRow(&info.TimestampVersion)},
	}
}

func (ptx *postgresTransactionAdapter) precommitQuery(ctx context.Context, opts PrecommitQuery) (_ *PrecommitInfo, err error) {
	defer mon.Task()(&ctx)(&err)

	return runPrecommitQuery(ctx, ptx.tx, ptx.postgresAdapter.log, ptx.postgresAdapter.config, postgresPrecommitDialect, ptx.precommitLead, opts)
}

func (tx *tidbTransactionAdapter) precommitQuery(ctx context.Context, opts PrecommitQuery) (_ *PrecommitInfo, err error) {
	defer mon.Task()(&ctx)(&err)

	return runPrecommitQuery(ctx, tx.tx, tx.tidbAdapter.log, tx.tidbAdapter.config, tidbPrecommitDialect, tx.precommitLead, opts)
}

// runPrecommitQuery sends the queries of opts as one batch, after those of lead, in the SQL of d.
func runPrecommitQuery(ctx context.Context, exec tagsql.ExecQueryer, log *zap.Logger, config *Config, d precommitDialect, lead func(PrecommitQuery, *PrecommitInfo) []dx.Query, opts PrecommitQuery) (_ *PrecommitInfo, err error) {
	var info PrecommitInfo
	info.ObjectStream = opts.ObjectStream

	var queryHighest dx.Query
	if !opts.ExcludeHighestVersion {
		queryHighest = dx.Query{
			Statement: `
				SELECT version
				FROM objects
				WHERE (project_id, bucket_name, object_key) = (` + d.params(3) + `)
					AND version > 0
				ORDER BY version DESC
				LIMIT 1
				` + d.forUpdate,
			Args: []any{opts.ProjectID, opts.BucketName, opts.ObjectKey},
			Do:   dx.ScanRowOptional(&info.HighestVersion),
		}
	}

	var pending PrecommitPendingObject
	var queryPending, querySegments dx.Query
	if opts.Pending {
		values := []any{
			&pending.CreatedAt,
			&pending.Encryption, &pending.RetentionMode, &pending.RetainUntil,
		}

		additionalColumns := ""
		if !opts.ExcludeFromPending.ExpiresAt {
			additionalColumns = ", expires_at"

			values = append(values, &pending.ExpiresAt)
		}
		if !opts.ExcludeFromPending.EncryptedUserData {
			additionalColumns += `,
				encrypted_metadata,
				encrypted_metadata_nonce,
				encrypted_metadata_encrypted_key,
				encrypted_etag,
				checksum`

			values = append(values,
				&pending.EncryptedMetadata,
				&pending.EncryptedMetadataNonce,
				&pending.EncryptedMetadataEncryptedKey,
				&pending.EncryptedETag,
				&pending.Checksum,
			)
		}

		queryPending = dx.Query{
			Statement: `
				SELECT created_at,
					encryption,
					retention_mode,
					retain_until
					` + additionalColumns + `
				FROM objects
				WHERE (project_id, bucket_name, object_key, version, stream_id) = (` + d.params(5) + `)
					AND status = ` + statusPending + `
				ORDER BY version DESC
				LIMIT 1`,
			Args: []any{opts.ProjectID, opts.BucketName, opts.ObjectKey, opts.Version, opts.StreamID},
			Do: func(rows dx.Rows) error {
				err := dx.ScanRow(values...)(rows)
				if errors.Is(err, sql.ErrNoRows) {
					// TODO: should we return different error when the object is already committed?
					return ErrObjectNotFound.Wrap(Error.New("object with specified version and pending status is missing"))
				}
				return err
			},
		}

		// segments - query segments regardless of whether pending object was queried or excluded
		querySegments = dx.Query{
			Statement: `
				SELECT position, encrypted_size, plain_offset, plain_size
				FROM segments
				WHERE stream_id = ` + d.param(1) + `
				ORDER BY position`,
			Args: []any{opts.StreamID},
			Do: func(rows dx.Rows) error {
				info.Segments = []PrecommitSegment{}
				for rows.Next() {
					var segment PrecommitSegment
					if err := rows.Scan(&segment.Position, &segment.EncryptedSize, &segment.PlainOffset, &segment.PlainSize); err != nil {
						return Error.Wrap(err)
					}
					info.Segments = append(info.Segments, segment)
				}
				return nil
			},
		}
	}

	var queryHighestVisible dx.Query
	if opts.HighestVisible {
		// A conditional operation checks the highest visible version, so for it that's a locking
		// read where the dialect locks rows. On TiDB a locking read reads the latest committed row,
		// while a plain read reads the transaction's snapshot, which misses what the transaction
		// that held the location's lock committed meanwhile.
		lock := ""
		if opts.Conditional {
			lock = d.forUpdate
		}
		queryHighestVisible = dx.Query{
			Statement: `
				SELECT status, stream_id
				FROM objects
				WHERE (project_id, bucket_name, object_key) = (` + d.params(3) + `)
					AND version > 0
					AND status IN ` + statusesVisible + `
					AND (expires_at IS NULL OR expires_at > ` + d.now + `)
				ORDER BY version DESC
				LIMIT 1
				` + lock,
			Args: []any{opts.ProjectID, opts.BucketName, opts.ObjectKey},
			Do:   dx.ScanRowOptional(&info.HighestVisible, &info.HighestVisibleStreamID),
		}
	}

	var queryUnversioned dx.Query
	if opts.FullUnversioned {
		queryUnversioned = dx.Query{
			Statement: `
				SELECT ` + postgresObjectColumns() + `
				FROM objects
				WHERE (project_id, bucket_name, object_key) = (` + d.params(3) + `)
					AND version > 0
					AND status IN ` + statusesUnversioned + `
				` + d.forUpdate,
			Args: []any{opts.ProjectID, opts.BucketName, opts.ObjectKey},
			Do: func(rows dx.Rows) error {
				for rows.Next() {
					var unversioned RawObject
					if err := rows.Scan(postgresObjectScan(&unversioned)...); err != nil {
						return Error.Wrap(err)
					}
					if info.FullUnversioned != nil {
						logMultipleCommittedVersionsError(log, opts.ObjectStream.Location())
						return Error.New(multipleCommittedVersionsErrMsg)
					}
					info.FullUnversioned = &unversioned
					info.Unversioned = PrecommitUnversionedObjectFromObject(&unversioned)
				}
				return nil
			},
		}
	} else if opts.Unversioned {
		queryUnversioned = dx.Query{
			Statement: `
				SELECT version, stream_id, retention_mode, retain_until,
					created_at, status, total_encrypted_size
				FROM objects
				WHERE (project_id, bucket_name, object_key) = (` + d.params(3) + `)
					AND version > 0
					AND status IN ` + statusesUnversioned + `
				` + d.forUpdate,
			Args: []any{opts.ProjectID, opts.BucketName, opts.ObjectKey},
			Do: func(rows dx.Rows) error {
				for rows.Next() {
					var unversioned PrecommitUnversionedObject
					if err := rows.Scan(&unversioned.Version, &unversioned.StreamID, &unversioned.RetentionMode, &unversioned.RetainUntil,
						&unversioned.CreatedAt, &unversioned.Status, &unversioned.TotalEncryptedSize); err != nil {
						return Error.Wrap(err)
					}
					if info.Unversioned != nil {
						logMultipleCommittedVersionsError(log, opts.ObjectStream.Location())
						return Error.New(multipleCommittedVersionsErrMsg)
					}
					info.Unversioned = &unversioned
				}
				return nil
			},
		}
	}

	queries := append(lead(opts, &info),
		queryHighest,
		queryPending,
		querySegments,
		queryHighestVisible,
		queryUnversioned,
	)
	if err := dx.Do(ctx, exec, queries...); err != nil {
		return nil, err
	}
	if opts.Pending {
		info.Pending = &pending
	}

	if hook := config.TestingAfterPrecommitQuery; hook != nil {
		hook(opts.ObjectStream)
	}
	return &info, nil
}
