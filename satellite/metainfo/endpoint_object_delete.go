// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package metainfo

import (
	"bytes"
	"context"
	"fmt"
	"time"
	"unsafe"

	"go.uber.org/zap"
	"golang.org/x/exp/slices"

	"storj.io/common/macaroon"
	"storj.io/common/pb"
	"storj.io/common/rpc/rpcstatus"
	"storj.io/common/storj"
	"storj.io/common/uuid"
	"storj.io/storj/satellite/accounting"
	"storj.io/storj/satellite/buckets"
	"storj.io/storj/satellite/console"
	"storj.io/storj/satellite/internalpb"
	"storj.io/storj/satellite/metabase"
	"storj.io/storj/shared/s3event"
)

// BeginDeleteObject begins object deletion process.
func (endpoint *Endpoint) BeginDeleteObject(ctx context.Context, req *pb.ObjectBeginDeleteRequest) (resp *pb.ObjectBeginDeleteResponse, err error) {
	defer mon.Task()(&ctx)(&err)

	if err = validateRequestSimple(req); err != nil {
		return nil, err
	}

	now := time.Now()

	// Like DeleteObjects, an invalid condition is refused first.
	ifMatch, err := endpoint.ifMatchFromProto(ctx, req.IfMatch, req.IfMatchStreamId)
	if err != nil {
		return nil, err
	}
	conditional := !ifMatch.IsZero()
	if conditional && (len(req.ObjectVersion) > 0 || req.NullVersion) {
		return nil, rpcstatus.Error(rpcstatus.InvalidArgument, "A deletion can't be conditional when it names an object version")
	}
	if conditional && req.GetStatus() == int32(metabase.Pending) {
		return nil, rpcstatus.Error(rpcstatus.InvalidArgument, "A deletion of a pending object can't be conditional")
	}

	var canRead, canList, canGetRetention bool

	actions := []VerifyPermission{
		{
			Action: macaroon.Action{
				Op:            macaroon.ActionDelete,
				Bucket:        req.Bucket,
				EncryptedPath: req.EncryptedObjectKey,
				Time:          now,
			},
		}, {
			Action: macaroon.Action{
				Op:            macaroon.ActionRead,
				Bucket:        req.Bucket,
				EncryptedPath: req.EncryptedObjectKey,
				Time:          now,
			},
			ActionPermitted: &canRead,
			// Like S3, a condition on a version needs permission to read the object, but
			// If-Match * doesn't.
			Optional: ifMatch.StreamID.IsZero(),
		}, {
			Action: macaroon.Action{
				Op:            macaroon.ActionList,
				Bucket:        req.Bucket,
				EncryptedPath: req.EncryptedObjectKey,
				Time:          now,
			},
			ActionPermitted: &canList,
			Optional:        true,
		}, {
			Action: macaroon.Action{
				Op:            macaroon.ActionGetObjectRetention,
				Bucket:        req.Bucket,
				EncryptedPath: req.EncryptedObjectKey,
				Time:          now,
			},
			ActionPermitted: &canGetRetention,
			Optional:        true,
		},
	}

	if req.BypassGovernanceRetention {
		actions = append(actions, VerifyPermission{
			Action: macaroon.Action{
				Op:            macaroon.ActionBypassGovernanceRetention,
				Bucket:        req.Bucket,
				EncryptedPath: req.EncryptedObjectKey,
				Time:          now,
			},
		})
	}

	keyInfo, err := endpoint.ValidateAuthN(ctx, req.Header, console.RateLimitDelete, actions...)
	if err != nil {
		return nil, err
	}
	endpoint.usageTracking(keyInfo, req.Header, fmt.Sprintf("%T", req), req.Bucket)

	var deletedObjects []*pb.Object

	if req.NullVersion && req.GetStatus() == int32(metabase.Pending) {
		return nil, rpcstatus.Error(rpcstatus.InvalidArgument, "null_version cannot be used for a pending object")
	}

	if req.GetStatus() == int32(metabase.Pending) {
		if req.StreamId == nil {
			return nil, rpcstatus.Error(rpcstatus.InvalidArgument, "StreamID missing")
		}
		var pbStreamID *internalpb.StreamID
		pbStreamID, err = endpoint.unmarshalSatStreamID(ctx, *(req.StreamId))
		// permissions were checked against the request location, so the stream ID must point to the same object.
		if err == nil && (!bytes.Equal(pbStreamID.Bucket, req.Bucket) || !bytes.Equal(pbStreamID.EncryptedObjectKey, req.EncryptedObjectKey)) {
			err = metabase.ErrObjectNotFound.Wrap(metabase.Error.New("no rows deleted"))
		}
		if err == nil {
			var streamID uuid.UUID
			streamID, err = uuid.FromBytes(pbStreamID.StreamId)
			if err == nil {
				deletedObjects, err = endpoint.DeletePendingObject(ctx, metabase.DeletePendingObject{
					ObjectStream: metabase.ObjectStream{
						ProjectID:  keyInfo.ProjectID,
						BucketName: metabase.BucketName(pbStreamID.Bucket),
						ObjectKey:  metabase.ObjectKey(pbStreamID.EncryptedObjectKey),
						Version:    metabase.Version(pbStreamID.Version),
						StreamID:   streamID,
					},
				})
			}
		}
	} else {
		deletedObjects, err = endpoint.DeleteCommittedObject(ctx, DeleteCommittedObject{
			ObjectLocation: metabase.ObjectLocation{
				ProjectID:  keyInfo.ProjectID,
				BucketName: metabase.BucketName(req.Bucket),
				ObjectKey:  metabase.ObjectKey(req.EncryptedObjectKey),
			},
			ProjectPublicID:     keyInfo.ProjectPublicID,
			Version:             req.ObjectVersion,
			NullVersion:         req.NullVersion,
			BypassGovernance:    req.BypassGovernanceRetention,
			ReportMissingBucket: req.ReportMissingBucket,
			IfMatch:             ifMatch,
		})
	}
	if err != nil {
		// A missing bucket is reported to those who ask, who may delete from it, and for
		// conditional deletions, like S3 does.
		if (req.ReportMissingBucket || conditional) && errMissingBucket.Has(err) {
			return nil, err
		}
		// No error info is returned if neither Read nor List permission is granted, unless the
		// deletion is conditional, which must not report a failed condition as a success.
		if !conditional && !canRead && !canList {
			return &pb.ObjectBeginDeleteResponse{}, nil
		}
		return nil, endpoint.ConvertMetabaseErr(err)
	}

	var object *pb.Object
	if canRead || canList {
		// Info about deleted object is returned only if either Read, or List permission is granted
		if err != nil {
			endpoint.log.Error("failed to construct deleted object information",
				zap.Stringer("public_id", keyInfo.ProjectPublicID),
				zap.Stringer("bucket", metabase.BucketName(req.Bucket)),
				zap.String("encrypted_path", string(req.EncryptedObjectKey)),
				zap.Error(err),
			)
		}
		if len(deletedObjects) > 0 {
			object = deletedObjectResponse(deletedObjects)
			if !canGetRetention {
				object.Retention = nil
			}
		}
	}

	endpoint.log.Debug("Object Delete", zap.Stringer("public_id", keyInfo.ProjectPublicID), zap.String("operation", "delete"), zap.String("type", "object"))
	mon.Meter("req_delete_object").Mark(1)

	return &pb.ObjectBeginDeleteResponse{
		Object: object,
	}, nil
}

// deletedObjectResponse returns the object that describes the result of a
// deletion. A deletion in a bucket with suspended versioning removes the
// unversioned object and creates a delete marker; the response describes the
// marker, as it is the deletion's visible result. The result lists removed
// objects before created markers, and deleting an unversioned delete marker
// again removes it before creating its replacement, so the last marker is the
// deletion's result.
func deletedObjectResponse(deletedObjects []*pb.Object) *pb.Object {
	for i := len(deletedObjects) - 1; i >= 0; i-- {
		if deletedObjects[i].Status == pb.Object_DELETE_MARKER_UNVERSIONED || deletedObjects[i].Status == pb.Object_DELETE_MARKER_VERSIONED {
			return deletedObjects[i]
		}
	}
	return deletedObjects[0]
}

// DeleteCommittedObject contains arguments necessary for deleting a committed version
// of an object via the (*Endpoint).DeleteCommittedObject method.
type DeleteCommittedObject struct {
	metabase.ObjectLocation
	ProjectPublicID  uuid.UUID
	Version          []byte
	NullVersion      bool
	BypassGovernance bool

	// ReportMissingBucket makes a missing bucket an error, rather than a deletion of nothing.
	ReportMissingBucket bool

	// IfMatch makes deleting the latest version conditional, like
	// metabase.DeleteObjectLastCommitted's. Version must be empty with it.
	IfMatch metabase.IfMatch
}

// DeleteCommittedObject deletes all the pieces of the storage nodes that belongs
// to the specified object.
//
// NOTE: this method is exported for being able to individually test it without
// having import cycles.
func (endpoint *Endpoint) DeleteCommittedObject(ctx context.Context, opts DeleteCommittedObject) (deletedObjects []*pb.Object, err error) {
	defer mon.Task()(&ctx, opts.ProjectID.String(), opts.BucketName, opts.ObjectKey)(&err)

	req := metabase.ObjectLocation{
		ProjectID:  opts.ProjectID,
		BucketName: opts.BucketName,
		ObjectKey:  opts.ObjectKey,
	}

	// TODO(ver): for production we need to avoid somehow additional GetBucket call
	bucketData, err := endpoint.buckets.GetBucket(ctx, []byte(opts.BucketName), opts.ProjectID)
	if err != nil {
		if buckets.ErrBucketNotFound.Has(err) {
			if opts.ReportMissingBucket || !opts.IfMatch.IsZero() {
				return nil, bucketNotFoundError([]byte(opts.BucketName))
			}
			return nil, nil
		}
		return nil, endpoint.ConvertKnownErrWithMessage(err, "unable to get bucket state")
	}

	var result metabase.DeleteObjectResult
	if opts.NullVersion {
		var nullObject metabase.Object
		nullObject, err = endpoint.metabase.GetObjectNullVersion(ctx, metabase.GetObjectNullVersion{
			ObjectLocation: req,
		})
		if err != nil {
			if metabase.ErrObjectNotFound.Has(err) {
				// S3 treats deleting a version that does not exist as a no-op.
				return nil, nil
			}
			return nil, Error.Wrap(err)
		}

		result, err = endpoint.metabase.DeleteObjectExactVersion(ctx, metabase.DeleteObjectExactVersion{
			ObjectLocation: req,
			Version:        nullObject.Version,
			StreamIDSuffix: nullObject.StreamVersionID().StreamIDSuffix(),

			ObjectLock: metabase.ObjectLockDeleteOptions{
				Enabled:          bucketData.ObjectLock.Enabled,
				BypassGovernance: opts.BypassGovernance,
			},

			TransmitEvent: endpoint.shouldTransmitEvent(ctx, opts.ProjectID, opts.BucketName.String(), []byte(opts.ObjectKey), s3event.ObjectRemovedDelete.S3Name()),
		})
	} else if len(opts.Version) == 0 {
		versioned := bucketData.Versioning == buckets.VersioningEnabled
		suspended := bucketData.Versioning == buckets.VersioningSuspended

		result, err = endpoint.metabase.DeleteObjectLastCommitted(ctx, metabase.DeleteObjectLastCommitted{
			ObjectLocation: req,
			Versioned:      versioned,
			Suspended:      suspended,

			ObjectLock: metabase.ObjectLockDeleteOptions{
				Enabled:          bucketData.ObjectLock.Enabled,
				BypassGovernance: opts.BypassGovernance,
			},

			IfMatch: opts.IfMatch,

			// Check both event types since DeleteObjectLastCommitted can either delete an object
			// or create a delete marker depending on bucket versioning state.
			TransmitEvent: endpoint.shouldTransmitEvent(ctx, opts.ProjectID, opts.BucketName.String(), []byte(opts.ObjectKey),
				s3event.ObjectRemovedDelete.S3Name(), s3event.ObjectRemovedDeleteMarkerCreated.S3Name()),
		})
		if err != nil {
			return nil, Error.Wrap(err)
		}
	} else {
		var sv metabase.StreamVersionID
		sv, err = metabase.StreamVersionIDFromBytes(opts.Version)
		if err != nil {
			return nil, err
		}
		result, err = endpoint.metabase.DeleteObjectExactVersion(ctx, metabase.DeleteObjectExactVersion{
			ObjectLocation: req,
			Version:        sv.Version(),
			StreamIDSuffix: sv.StreamIDSuffix(),

			ObjectLock: metabase.ObjectLockDeleteOptions{
				Enabled:          bucketData.ObjectLock.Enabled,
				BypassGovernance: opts.BypassGovernance,
			},

			TransmitEvent: endpoint.shouldTransmitEvent(ctx, opts.ProjectID, opts.BucketName.String(), []byte(opts.ObjectKey), s3event.ObjectRemovedDelete.S3Name()),
		})
	}
	if err != nil {
		return nil, Error.Wrap(err)
	}

	if len(result.Removed) > 0 && endpoint.remainderChargeRecorder != nil {
		endpoint.remainderChargeRecorder.Record(ctx, accounting.RecordRemainderChargesParams{
			ProjectID:       opts.ProjectID,
			ProjectPublicID: opts.ProjectPublicID,
			BucketName:      opts.BucketName.String(),
			Placement:       bucketData.Placement,
			ObjectsFunc: func() []metabase.DeleteObjectsInfo {
				objectInfo := make([]metabase.DeleteObjectsInfo, len(result.Removed))
				for i, obj := range result.Removed {
					objectInfo[i] = metabase.DeleteObjectsInfo{
						StreamVersionID:    obj.StreamVersionID(),
						Status:             obj.Status,
						CreatedAt:          obj.CreatedAt,
						TotalEncryptedSize: obj.TotalEncryptedSize,
					}
				}
				return objectInfo
			},
			DeletedAt: time.Now(),
		})
	}

	deletedObjects, err = endpoint.deleteObjectResultToProto(ctx, result)
	if err != nil {
		endpoint.log.Error("failed to convert delete object result",
			zap.Stringer("public_project_id", opts.ProjectPublicID),
			zap.String("bucket", opts.BucketName.String()),
			zap.Binary("object", []byte(opts.ObjectKey)),
			zap.Error(err),
		)
		return nil, Error.Wrap(err)
	}

	return deletedObjects, nil
}

// DeletePendingObject deletes all the pieces of the storage nodes that belongs
// to the specified pending object.
//
// NOTE: this method is exported for being able to individually test it without
// having import cycles.
func (endpoint *Endpoint) DeletePendingObject(ctx context.Context, opts metabase.DeletePendingObject) (deletedObjects []*pb.Object, err error) {
	result, err := endpoint.metabase.DeletePendingObject(ctx, opts)
	if err != nil {
		return nil, err
	}

	return endpoint.deleteObjectResultToProto(ctx, result)
}

func (endpoint *Endpoint) deleteObjectResultToProto(ctx context.Context, result metabase.DeleteObjectResult) (deletedObjects []*pb.Object, err error) {
	deletedObjects = make([]*pb.Object, 0, len(result.Removed)+len(result.Markers))
	for _, object := range result.Removed {
		deletedObject, err := endpoint.objectToProto(ctx, object)
		if err != nil {
			return nil, err
		}
		deletedObjects = append(deletedObjects, deletedObject)
	}
	for _, object := range result.Markers {
		deletedObject, err := endpoint.objectToProto(ctx, object)
		if err != nil {
			return nil, err
		}
		deletedObjects = append(deletedObjects, deletedObject)
	}

	return deletedObjects, nil
}

// DeleteObjects deletes multiple objects from a bucket.
func (endpoint *Endpoint) DeleteObjects(ctx context.Context, req *pb.DeleteObjectsRequest) (resp *pb.DeleteObjectsResponse, err error) {
	defer mon.Task()(&ctx)(&err)

	if !endpoint.config.DeleteObjectsEnabled {
		return nil, rpcstatus.Error(rpcstatus.Unimplemented, "Unimplemented")
	}

	if err = endpoint.validateDeleteObjectsRequestSimple(req); err != nil {
		return nil, err
	}

	key, keyInfo, err := endpoint.validateBasic(ctx, req.Header, console.RateLimitDelete)
	if err != nil {
		return nil, err
	}

	if endpoint.migrationModeFlag.Enabled() {
		if _, found := endpoint.config.TestingMigratedProjects[keyInfo.ProjectID]; !found {
			return nil, rpcstatus.Error(rpcstatus.ResourceExhausted, "try again later")
		}
	}

	// Check the conditions after authentication, since each stream ID costs a signature check.
	conditions := make(map[*pb.DeleteObjectsRequestItem]metabase.IfMatch)
	for _, item := range req.Items {
		ifMatch, err := endpoint.ifMatchFromProto(ctx, item.IfMatch, item.IfMatchStreamId)
		if err != nil {
			return nil, err
		}
		if ifMatch.IsZero() {
			continue
		}
		if len(item.ObjectVersion) > 0 || item.NullVersion {
			return nil, rpcstatus.Error(rpcstatus.InvalidArgument, "A deletion can't be conditional when it names an object version")
		}
		conditions[item] = ifMatch
	}

	endpoint.usageTracking(keyInfo, req.Header, fmt.Sprintf("%T", req), req.Bucket)

	deduplicateDeleteObjectsItems(req)

	resp = &pb.DeleteObjectsResponse{
		Items: make([]*pb.DeleteObjectsResponseItem, 0, len(req.Items)),
	}

	now := time.Now()

	// Return early if the requester has no access to this bucket.
	if key.Check(ctx, keyInfo.Secret, keyInfo.Version, macaroon.Action{
		Op:     macaroon.ActionRead,
		Bucket: req.Bucket,
		Time:   now,
	}, endpoint.revocations) != nil {
		for _, item := range req.Items {
			resp.Items = append(resp.Items, &pb.DeleteObjectsResponseItem{
				EncryptedObjectKey:     item.EncryptedObjectKey,
				RequestedObjectVersion: item.ObjectVersion,
				RequestedNullVersion:   item.NullVersion,
				Status:                 pb.DeleteObjectsResponseItem_UNAUTHORIZED,
			})
		}
		return resp, nil
	}

	bucket, err := endpoint.buckets.GetBucket(ctx, req.Bucket, keyInfo.ProjectID)
	if err != nil {
		if buckets.ErrBucketNotFound.Has(err) {
			return nil, rpcstatus.Error(rpcstatus.BucketNotFound, "The specified bucket was not found")
		}
		return nil, endpoint.ConvertKnownErrWithMessage(err, "unable to get bucket state")
	}

	allowedObjectKeys := make(map[string]bool, len(req.Items))
	readableObjectKeys := make(map[string]bool)
	var numAllowedObjectKeys int
	for _, item := range req.Items {
		objectKey := unsafeBytesToString(item.EncryptedObjectKey)

		allowed, ok := allowedObjectKeys[objectKey]
		if !ok {
			action := macaroon.Action{
				Op:            macaroon.ActionDelete,
				Bucket:        req.Bucket,
				EncryptedPath: item.EncryptedObjectKey,
				Time:          now,
			}

			// TODO: Every invocation of key.Check validates the macaroon, unmarshalls its caveats,
			// and checks the revocation DB. These operations only need to occur once.
			allowed = key.Check(ctx, keyInfo.Secret, keyInfo.Version, action, endpoint.revocations) == nil
			if allowed && req.BypassGovernanceRetention {
				action.Op = macaroon.ActionBypassGovernanceRetention
				allowed = key.Check(ctx, keyInfo.Secret, keyInfo.Version, action, endpoint.revocations) == nil
			}

			allowedObjectKeys[objectKey] = allowed

			if allowed {
				numAllowedObjectKeys++
			}
		}

		// Like S3, a condition on a version needs permission to read the object, but If-Match *
		// doesn't.
		if allowed && !conditions[item].StreamID.IsZero() {
			readable, ok := readableObjectKeys[objectKey]
			if !ok {
				readable = key.Check(ctx, keyInfo.Secret, keyInfo.Version, macaroon.Action{
					Op:            macaroon.ActionRead,
					Bucket:        req.Bucket,
					EncryptedPath: item.EncryptedObjectKey,
					Time:          now,
				}, endpoint.revocations) == nil
				readableObjectKeys[objectKey] = readable
			}
			if !readable {
				resp.Items = append(resp.Items, &pb.DeleteObjectsResponseItem{
					EncryptedObjectKey: item.EncryptedObjectKey,
					Status:             pb.DeleteObjectsResponseItem_UNAUTHORIZED,
				})
				continue
			}
		}

		if !allowed {
			resp.Items = append(resp.Items, &pb.DeleteObjectsResponseItem{
				EncryptedObjectKey:     item.EncryptedObjectKey,
				RequestedObjectVersion: item.ObjectVersion,
				RequestedNullVersion:   item.NullVersion,
				Status:                 pb.DeleteObjectsResponseItem_UNAUTHORIZED,
			})
		}
	}

	if numAllowedObjectKeys > 0 {
		deleteObjectsOpts := metabase.DeleteObjects{
			ProjectID:  keyInfo.ProjectID,
			BucketName: metabase.BucketName(req.Bucket),

			Versioned: bucket.Versioning == buckets.VersioningEnabled,
			Suspended: bucket.Versioning == buckets.VersioningSuspended,
			ObjectLock: metabase.ObjectLockDeleteOptions{
				Enabled:          bucket.ObjectLock.Enabled,
				BypassGovernance: req.BypassGovernanceRetention,
			},

			Items: make([]metabase.DeleteObjectsItem, 0, numAllowedObjectKeys),

			// Check both event types since we don't know beforehand whether objects will be deleted
			// or delete markers will be created.
			TransmitEvent: endpoint.shouldTransmitEvent(ctx, keyInfo.ProjectID, string(req.Bucket), nil,
				s3event.ObjectRemovedDelete.S3Name(), s3event.ObjectRemovedDeleteMarkerCreated.S3Name()),
		}

		for _, item := range req.Items {
			objectKey := unsafeBytesToString(item.EncryptedObjectKey)
			ifMatch := conditions[item]
			if !allowedObjectKeys[objectKey] || !ifMatch.StreamID.IsZero() && !readableObjectKeys[objectKey] {
				continue
			}

			deleteObjectsItem := metabase.DeleteObjectsItem{
				ObjectKey:   metabase.ObjectKey(objectKey),
				NullVersion: item.NullVersion,
			}
			if len(item.ObjectVersion) != 0 {
				deleteObjectsItem.StreamVersionID = metabase.StreamVersionID(item.ObjectVersion)
			}
			deleteObjectsItem.IfMatch = ifMatch
			deleteObjectsOpts.Items = append(deleteObjectsOpts.Items, deleteObjectsItem)
		}

		// Every item may have been refused for a condition on a version without read access.
		if len(deleteObjectsOpts.Items) == 0 {
			return resp, nil
		}

		deleteObjectsResult, err := endpoint.metabase.DeleteObjects(ctx, deleteObjectsOpts)
		if err != nil {
			endpoint.log.Error("error deleting objects",
				zap.Stringer("public_id", keyInfo.ProjectPublicID),
				zap.Stringer("bucket", metabase.BucketName(req.Bucket)),
				zap.Error(err),
			)
		}

		if len(deleteObjectsResult.Items) > 0 && endpoint.remainderChargeRecorder != nil {
			endpoint.remainderChargeRecorder.Record(ctx, accounting.RecordRemainderChargesParams{
				ProjectID:       keyInfo.ProjectID,
				ProjectPublicID: keyInfo.ProjectPublicID,
				BucketName:      string(req.Bucket),
				Placement:       bucket.Placement,
				ObjectsFunc: func() []metabase.DeleteObjectsInfo {
					// The latest and an explicit version can name the same deletion.
					type removal struct {
						key     metabase.ObjectKey
						version metabase.StreamVersionID
					}
					seen := make(map[removal]bool)
					var removedObjects []metabase.DeleteObjectsInfo
					for _, item := range deleteObjectsResult.Items {
						if item.Removed == nil {
							continue
						}
						id := removal{item.ObjectKey, item.Removed.StreamVersionID}
						if seen[id] {
							continue
						}
						seen[id] = true
						removedObjects = append(removedObjects, *item.Removed)
					}
					return removedObjects
				},
				DeletedAt: time.Now(),
			})
		}

		addDeleteObjectsResultToProto(resp, deleteObjectsResult, req.Quiet)
	}

	return resp, nil
}

func addDeleteObjectsResultToProto(pbResult *pb.DeleteObjectsResponse, metabaseResult metabase.DeleteObjectsResult, quiet bool) {
	for _, metabaseItem := range metabaseResult.Items {
		if metabaseItem.Status == storj.DeleteObjectsStatusOK && quiet {
			continue
		}

		pbResponseItem := &pb.DeleteObjectsResponseItem{
			EncryptedObjectKey:   unsafeStringToBytes(string(metabaseItem.ObjectKey)),
			RequestedNullVersion: metabaseItem.RequestedNullVersion,
			Status:               pb.DeleteObjectsResponseItem_Status(metabaseItem.Status),
		}

		if !metabaseItem.RequestedStreamVersionID.IsZero() {
			pbResponseItem.RequestedObjectVersion = metabaseItem.RequestedStreamVersionID.Bytes()
		}

		if metabaseItem.Removed != nil {
			pbResponseItem.Removed = &pb.DeleteObjectsResponseItemInfo{
				ObjectVersion: metabaseItem.Removed.StreamVersionID.Bytes(),
				Status:        pb.Object_Status(metabaseItem.Removed.Status),
			}
		}

		if metabaseItem.Marker != nil {
			pbResponseItem.Marker = &pb.DeleteObjectsResponseItemInfo{
				ObjectVersion: metabaseItem.Marker.StreamVersionID.Bytes(),
				Status:        pb.Object_Status(metabaseItem.Marker.Status),
			}
		}

		pbResult.Items = append(pbResult.Items, pbResponseItem)
	}
}

// deduplicateDeleteObjectsItems removes the items of req that repeat another's version. Like S3,
// the first one is kept, so a condition on a later one is ignored.
func deduplicateDeleteObjectsItems(req *pb.DeleteObjectsRequest) {
	slices.SortStableFunc(req.Items, cmpDeleteObjectsRequestItem)

	compacted := slices.CompactFunc(req.Items, func(a, b *pb.DeleteObjectsRequestItem) bool {
		return cmpDeleteObjectsRequestItem(a, b) == 0
	})

	// Zero the pointers to the discarded items so that they can be garbage collected
	for i := len(compacted); i < len(req.Items); i++ {
		req.Items[i] = nil
	}

	req.Items = compacted
}

func cmpDeleteObjectsRequestItem(a, b *pb.DeleteObjectsRequestItem) int {
	if cmp := cmpBytes(a.EncryptedObjectKey, b.EncryptedObjectKey); cmp != 0 {
		return cmp
	}
	if a.NullVersion != b.NullVersion {
		if !a.NullVersion {
			return -1
		}
		return 1
	}
	return cmpBytes(a.ObjectVersion, b.ObjectVersion)
}

// unsafeBytesToString returns a string backed by the given byte slice.
// It can be used in cases where allocations should be minimized.
// The byte slice is expected to remain constant throughout the string's lifetime.
func unsafeBytesToString(b []byte) string {
	numBytes := len(b)
	if numBytes == 0 {
		return ""
	}
	return unsafe.String(&b[0], numBytes)
}

// unsafeStringToBytes returns a byte slice aliasing the given string.
// It can be used in cases where allocations should be minimized.
// The byte slice should not be modified.
func unsafeStringToBytes(s string) []byte {
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

// cmpBytes performs a shortlex comparison of the provided byte slices, returning -1, 0, or 1
// if the first slice is less than, equal to, or greater than the second, respectively.
func cmpBytes(a, b []byte) int {
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}

	for i := 0; i < len(a); i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}

	return 0
}
