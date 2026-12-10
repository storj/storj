// Copyright (C) 2020 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase

import (
	"context"
	"time"

	"github.com/zeebo/errs"

	"storj.io/common/storj"
	"storj.io/common/uuid"
)

// DeleteObjectsMaxItems is the maximum amount of items that are allowed
// in a DeleteObjects request.
const DeleteObjectsMaxItems = 1000

// DeleteObjects contains options for deleting multiple committed objects from a bucket.
type DeleteObjects struct {
	ProjectID  uuid.UUID
	BucketName BucketName
	Items      []DeleteObjectsItem

	Versioned bool
	Suspended bool

	ObjectLock ObjectLockDeleteOptions

	TransmitEvent bool
}

// DeleteObjectsItem describes the location of an object in a bucket to be deleted.
type DeleteObjectsItem struct {
	ObjectKey ObjectKey
	// NullVersion selects the object's null (unversioned) version instead of
	// the version named by StreamVersionID or the last committed version.
	NullVersion     bool
	StreamVersionID StreamVersionID

	// IfMatch makes deleting the latest version conditional, like DeleteObjectLastCommitted's.
	// StreamVersionID must be zero with it.
	IfMatch IfMatch
}

// deleteObjectsKey identifies the version that a DeleteObjects item deletes, whatever its condition.
type deleteObjectsKey struct {
	ObjectKey       ObjectKey
	NullVersion     bool
	StreamVersionID StreamVersionID
}

// key returns the version that item deletes.
func (item DeleteObjectsItem) key() deleteObjectsKey {
	return deleteObjectsKey{ObjectKey: item.ObjectKey, NullVersion: item.NullVersion, StreamVersionID: item.StreamVersionID}
}

// Verify verifies bucket object deletion request fields.
func (opts DeleteObjects) Verify() error {
	itemCount := len(opts.Items)
	switch {
	case opts.Versioned && opts.Suspended:
		return ErrInvalidRequest.New("Versioned and Suspended must not be simultaneously enabled")
	case opts.ProjectID.IsZero():
		return ErrInvalidRequest.New("ProjectID missing")
	case opts.BucketName == "":
		return ErrInvalidRequest.New("BucketName missing")
	case itemCount == 0:
		return ErrInvalidRequest.New("Items missing")
	case itemCount > DeleteObjectsMaxItems:
		return ErrInvalidRequest.New("Items is too long; expected <= %d, but got %d", DeleteObjectsMaxItems, itemCount)
	}
	for i, item := range opts.Items {
		if item.ObjectKey == "" {
			return ErrInvalidRequest.New("Items[%d].ObjectKey missing", i)
		}
		version := item.StreamVersionID.Version()
		if !item.StreamVersionID.IsZero() && version == 0 {
			return ErrInvalidRequest.New("Items[%d].StreamVersionID invalid: version is %v", i, version)
		}
		if !item.IfMatch.IsZero() && !item.StreamVersionID.IsZero() {
			return ErrInvalidRequest.New("Items[%d]: a condition must not be set with StreamVersionID", i)
		}
		if item.NullVersion && !item.StreamVersionID.IsZero() {
			return ErrInvalidRequest.New("Items[%d] specifies both NullVersion and StreamVersionID", i)
		}
		if item.NullVersion && !item.IfMatch.IsZero() {
			return ErrInvalidRequest.New("Items[%d]: a condition must not be set with NullVersion", i)
		}
	}
	return nil
}

// DeleteObjectsResult contains the results of an attempt to delete specific objects from a bucket.
type DeleteObjectsResult struct {
	Items               []DeleteObjectsResultItem
	DeletedSegmentCount int64
}

// DeleteObjectsResultItem contains the result of an attempt to delete a specific object from a bucket.
type DeleteObjectsResultItem struct {
	ObjectKey                ObjectKey
	RequestedNullVersion     bool
	RequestedStreamVersionID StreamVersionID
	RequestedIfMatch         IfMatch

	Removed *DeleteObjectsInfo
	Marker  *DeleteObjectsInfo

	Status storj.DeleteObjectsStatus
}

// DeleteObjectsInfo contains information about an object that was deleted or a delete marker that was inserted
// as a result of processing a DeleteObjects request item.
type DeleteObjectsInfo struct {
	StreamVersionID    StreamVersionID
	Status             ObjectStatus
	CreatedAt          time.Time
	TotalEncryptedSize int64
}

// DeleteObjects deletes specific objects from a bucket.
func (db *DB) DeleteObjects(ctx context.Context, opts DeleteObjects) (result DeleteObjectsResult, err error) {
	defer mon.Task()(&ctx)(&err)

	if err := opts.Verify(); err != nil {
		return DeleteObjectsResult{}, errs.Wrap(err)
	}

	// DeleteObjectLastCommitted records the metrics of the latest versions it deletes, so these are
	// only those of the exact versions deleted.
	var exactDeletedObjects, exactDeletedSegments int
	defer func() {
		mon.Meter("object_delete").Mark(exactDeletedObjects)
		mon.Meter("segment_delete").Mark(exactDeletedSegments)
	}()

	adapter := db.ChooseAdapter(opts.ProjectID)
	processedOpts := opts.processResults()
	result.Items = processedOpts.results

	// Resolve the null versions before the last-committed items are processed, so
	// that each null-version item addresses the null version that existed before
	// the request. Otherwise, in a bucket with versioning suspended, a null-version
	// item would resolve the delete marker that a last-committed item for the same
	// key inserted earlier in the request and delete it, making an older version
	// visible again. A zero value means that the null version did not exist.
	nullStreamVersionIDs := make([]StreamVersionID, len(processedOpts.results))
	for i := range processedOpts.results {
		resultItem := &processedOpts.results[i]
		if !resultItem.RequestedNullVersion {
			continue
		}

		var nullObject Object
		nullObject, err = adapter.GetObjectNullVersion(ctx, GetObjectNullVersion{
			ObjectLocation: ObjectLocation{
				ProjectID:  opts.ProjectID,
				BucketName: opts.BucketName,
				ObjectKey:  resultItem.ObjectKey,
			},
		})
		if err != nil {
			if ErrObjectNotFound.Has(err) {
				err = nil
				continue
			}
			return result, Error.Wrap(err)
		}
		nullStreamVersionIDs[i] = nullObject.StreamVersionID()
	}

	for i := 0; i < processedOpts.lastCommittedCount; i++ {
		resultItem := &processedOpts.results[i]

		var deleteObjectResult DeleteObjectResult
		deleteObjectResult, err = db.DeleteObjectLastCommitted(ctx, DeleteObjectLastCommitted{
			ObjectLocation: ObjectLocation{
				ProjectID:  opts.ProjectID,
				BucketName: opts.BucketName,
				ObjectKey:  resultItem.ObjectKey,
			},
			Versioned:     opts.Versioned,
			Suspended:     opts.Suspended,
			ObjectLock:    opts.ObjectLock,
			IfMatch:       resultItem.RequestedIfMatch,
			TransmitEvent: opts.TransmitEvent,
		})

		result.DeletedSegmentCount += int64(deleteObjectResult.DeletedSegmentCount)

		if len(deleteObjectResult.Removed) > 0 {
			removed := deleteObjectResult.Removed[0]
			sv := removed.StreamVersionID()
			deleteInfo := &DeleteObjectsInfo{
				StreamVersionID:    sv,
				Status:             removed.Status,
				CreatedAt:          removed.CreatedAt,
				TotalEncryptedSize: removed.TotalEncryptedSize,
			}
			resultItem.Removed = deleteInfo
			resultItem.Status = storj.DeleteObjectsStatusOK

			if !opts.Versioned {
				// Handle the case where an object was specified twice in the deletion request:
				// once with a version omitted and once with a version set. We must ensure that
				// when the object is deleted, both result items that reference it are updated.
				if i, ok := processedOpts.resultsIndices[deleteObjectsKey{
					ObjectKey:       resultItem.ObjectKey,
					StreamVersionID: sv,
				}]; ok {
					processedOpts.results[i].Removed = deleteInfo
					processedOpts.results[i].Status = storj.DeleteObjectsStatusOK
				}
				// The same applies when the version is specified as the null version.
				if i, ok := processedOpts.resultsIndices[deleteObjectsKey{
					ObjectKey:   resultItem.ObjectKey,
					NullVersion: true,
				}]; ok && nullStreamVersionIDs[i] == sv {
					processedOpts.results[i].Removed = deleteInfo
					processedOpts.results[i].Status = storj.DeleteObjectsStatusOK
				}
			}
		}

		if len(deleteObjectResult.Markers) > 0 {
			marker := deleteObjectResult.Markers[0]
			resultItem.Marker = &DeleteObjectsInfo{
				StreamVersionID:    marker.StreamVersionID(),
				Status:             marker.Status,
				CreatedAt:          marker.CreatedAt,
				TotalEncryptedSize: marker.TotalEncryptedSize,
			}
			resultItem.Status = storj.DeleteObjectsStatusOK
		}

		if err != nil {
			switch {
			case ErrObjectLock.Has(err):
				resultItem.Status = storj.DeleteObjectsStatusLocked
				err = nil
			case ErrObjectNotFound.Has(err):
				// No object was found to delete, which is reported like any missing object.
				err = nil
			case ErrFailedPrecondition.Has(err):
				resultItem.Status = storj.DeleteObjectsStatusPreconditionFailed
				err = nil
			default:
				return result, err
			}
		}

		if resultItem.Status == storj.DeleteObjectsStatusInternalError {
			resultItem.Status = storj.DeleteObjectsStatusNotFound
		}
	}

	for i := processedOpts.lastCommittedCount; i < len(processedOpts.results); i++ {
		resultItem := &processedOpts.results[i]
		if resultItem.Status == storj.DeleteObjectsStatusOK {
			continue
		}

		if (opts.Versioned || opts.Suspended) && !resultItem.RequestedNullVersion {
			// Prevent the removal of a delete marker that was added in a previous iteration.
			if linkedItemIdx, ok := processedOpts.resultsIndices[deleteObjectsKey{
				ObjectKey: resultItem.ObjectKey,
			}]; ok {
				marker := processedOpts.results[linkedItemIdx].Marker
				if marker != nil && marker.StreamVersionID == resultItem.RequestedStreamVersionID {
					resultItem.Status = storj.DeleteObjectsStatusNotFound
					continue
				}
			}
		}

		streamVersionID := resultItem.RequestedStreamVersionID
		if resultItem.RequestedNullVersion {
			streamVersionID = nullStreamVersionIDs[i]
			if streamVersionID.IsZero() {
				// The object did not have a null version before the request. In
				// particular, it must not delete a delete marker that another item
				// in the request inserted into the null version.
				resultItem.Status = storj.DeleteObjectsStatusNotFound
				continue
			}
		}

		var deleteObjectResult DeleteObjectResult
		deleteObjectResult, err = adapter.DeleteObjectExactVersion(ctx, DeleteObjectExactVersion{
			ObjectLocation: ObjectLocation{
				ProjectID:  opts.ProjectID,
				BucketName: opts.BucketName,
				ObjectKey:  resultItem.ObjectKey,
			},
			Version:        streamVersionID.Version(),
			StreamIDSuffix: streamVersionID.StreamIDSuffix(),
			ObjectLock:     opts.ObjectLock,
			TransmitEvent:  opts.TransmitEvent,
		})

		result.DeletedSegmentCount += int64(deleteObjectResult.DeletedSegmentCount)
		exactDeletedObjects += len(deleteObjectResult.Removed)
		exactDeletedSegments += deleteObjectResult.DeletedSegmentCount

		if len(deleteObjectResult.Removed) > 0 {
			resultItem.Status = storj.DeleteObjectsStatusOK
			resultItem.Removed = &DeleteObjectsInfo{
				StreamVersionID:    streamVersionID,
				Status:             deleteObjectResult.Removed[0].Status,
				CreatedAt:          deleteObjectResult.Removed[0].CreatedAt,
				TotalEncryptedSize: deleteObjectResult.Removed[0].TotalEncryptedSize,
			}
		}

		if err != nil {
			if ErrObjectLock.Has(err) {
				resultItem.Status = storj.DeleteObjectsStatusLocked
				err = nil
			} else {
				return result, err
			}
		}

		if resultItem.Status == storj.DeleteObjectsStatusInternalError {
			resultItem.Status = storj.DeleteObjectsStatusNotFound
		}
	}

	return result, err
}

type deleteObjectsSetupInfo struct {
	results            []DeleteObjectsResultItem
	resultsIndices     map[deleteObjectsKey]int
	lastCommittedCount int
}

// processResults returns data that (*Adapter).DeleteObjects implementations require for executing database queries.
func (opts DeleteObjects) processResults() (info deleteObjectsSetupInfo) {
	// Like S3, only the first item for a version counts, so a condition on a later one is ignored.
	info.resultsIndices = make(map[deleteObjectsKey]int, len(opts.Items))
	for _, item := range opts.Items {
		key := item.key()
		if _, exists := info.resultsIndices[key]; !exists {
			info.resultsIndices[key] = -1
			if item.StreamVersionID.IsZero() && !item.NullVersion {
				info.lastCommittedCount++
			}
		}
	}

	info.results = make([]DeleteObjectsResultItem, len(info.resultsIndices))

	// We process last committed items first to allow for a simpler implementation
	// than what would otherwise be possible. This shouldn't result in any difference
	// in the result items' contents or the overall effect on the database.
	// If an object is requested for deletion both by last committed and exact version
	// request items, each result item should reflect the effects of processing its
	// respective request item in isolation, so the order in which the request items
	// are processed isn't significant. Conditional items are the exception: like S3,
	// they're checked against the latest version before exact version items delete it.

	lastCommittedCounter := 0
	versionedCounter := info.lastCommittedCount
	for _, item := range opts.Items {
		key := item.key()
		if info.resultsIndices[key] == -1 {
			counter := &lastCommittedCounter
			if !item.StreamVersionID.IsZero() || item.NullVersion {
				counter = &versionedCounter
			}
			info.results[*counter] = DeleteObjectsResultItem{
				ObjectKey:                item.ObjectKey,
				RequestedNullVersion:     item.NullVersion,
				RequestedStreamVersionID: item.StreamVersionID,
				RequestedIfMatch:         item.IfMatch,
			}
			info.resultsIndices[key] = *counter
			*counter++
		}
	}

	return info
}
