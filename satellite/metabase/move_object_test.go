// Copyright (C) 2021 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"storj.io/common/storj"
	"storj.io/common/testcontext"
	"storj.io/common/testrand"
	"storj.io/storj/satellite/metabase"
	"storj.io/storj/satellite/metabase/metabasetest"
	"storj.io/storj/shared/dbutil"
	"storj.io/storj/shared/tagsql"
)

func TestBeginMoveObject(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		obj := metabasetest.RandObjectStream()

		for _, test := range metabasetest.InvalidObjectLocations(obj.Location()) {
			test := test
			t.Run(test.Name, func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)
				metabasetest.BeginMoveObject{
					Opts: metabase.BeginMoveObject{
						ObjectLocation: test.ObjectLocation,
					},
					ErrClass: test.ErrClass,
					ErrText:  test.ErrText,
				}.Check(ctx, t, db)

				metabasetest.Verify{}.Check(ctx, t, db)
			})
		}

		t.Run("invalid segment limit", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 3)

			metabasetest.BeginMoveObject{
				Opts: metabase.BeginMoveObject{
					ObjectLocation: object.Location(),
					SegmentLimit:   0,
				},
				ErrText: "metabase: invalid request: Segment limit invalid: 0",
			}.Check(ctx, t, db)
		})

		t.Run("begin move object", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			expectedRawObjects := []metabase.RawObject{}
			expectedRawSegments := []metabase.RawSegment{}

			for _, expectedVersion := range []metabase.Version{1, 2, 3, 11} {
				obj.ObjectKey = metabasetest.RandObjectKey()
				obj.StreamID = testrand.UUID()
				obj.Version = expectedVersion

				userData := metabasetest.RandEncryptedUserDataWithChecksum()

				expectedObject, expectedSegments := metabasetest.CreateTestObject{
					CommitObject: &metabase.CommitObject{
						ObjectStream:         obj,
						EncryptedUserData:    userData,
						SetEncryptedMetadata: true,
					},
				}.Run(ctx, t, db, obj, 10)

				expectedRawObjects = append(expectedRawObjects, metabase.RawObject(expectedObject))

				var encKeyAndNonces []metabase.EncryptedKeyAndNonce
				for _, expectedSegment := range expectedSegments {
					encKeyAndNonces = append(encKeyAndNonces, metabase.EncryptedKeyAndNonce{
						EncryptedKeyNonce: expectedSegment.EncryptedKeyNonce,
						EncryptedKey:      expectedSegment.EncryptedKey,
						Position:          expectedSegment.Position,
					})

					expectedRawSegments = append(expectedRawSegments, metabase.RawSegment(expectedSegment))
				}

				metabasetest.BeginMoveObject{
					Opts: metabase.BeginMoveObject{
						ObjectLocation: obj.Location(),
						SegmentLimit:   10,
					},
					Result: metabase.BeginMoveObjectResult{
						StreamID:             expectedObject.StreamID,
						Version:              expectedVersion,
						EncryptedUserData:    userData,
						EncryptedKeysNonces:  encKeyAndNonces,
						EncryptionParameters: expectedObject.Encryption,
					},
				}.Check(ctx, t, db)
			}

			metabasetest.Verify{
				Objects:  expectedRawObjects,
				Segments: expectedRawSegments,
			}.Check(ctx, t, db)
		})

		t.Run("segment limit", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 3)

			metabasetest.BeginMoveObject{
				Opts: metabase.BeginMoveObject{
					ObjectLocation: object.Location(),
					SegmentLimit:   2,
				},
				ErrText: "metabase: invalid request: object has too many segments (3). Limit is 2.",
			}.Check(ctx, t, db)
		})
	})
}

func TestFinishMoveObject(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		obj := metabasetest.RandObjectStream()
		newBucketName := metabase.BucketName("New bucket name")

		for _, test := range metabasetest.InvalidObjectStreams(obj) {
			test := test
			t.Run(test.Name, func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)
				metabasetest.FinishMoveObject{
					Opts: metabase.FinishMoveObject{
						NewBucket:    newBucketName,
						ObjectStream: test.ObjectStream,
					},
					ErrClass: test.ErrClass,
					ErrText:  test.ErrText,
				}.Check(ctx, t, db)

				metabasetest.Verify{}.Check(ctx, t, db)
			})
		}

		t.Run("invalid NewBucket", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:                     obj,
					NewEncryptedObjectKey:            metabase.ObjectKey("\x01\x02\x03"),
					NewEncryptedMetadataEncryptedKey: []byte{1, 2, 3},
					NewEncryptedMetadataNonce:        testrand.Nonce(),
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "NewBucket is missing",
			}.Check(ctx, t, db)

			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("invalid NewEncryptedObjectKey", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:    newBucketName,
					ObjectStream: obj,
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "NewEncryptedObjectKey is missing",
			}.Check(ctx, t, db)

			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("invalid EncryptedMetadataNonce", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			numberOfSegments := 10
			newObjectKey := metabasetest.RandObjectKey()

			newObj, segments := metabasetest.CreateTestObject{
				CommitObject: &metabase.CommitObject{
					ObjectStream:         obj,
					SetEncryptedMetadata: true,
					EncryptedUserData:    metabasetest.RandEncryptedUserDataWithChecksum(),
				},
			}.Run(ctx, t, db, obj, byte(numberOfSegments))

			newEncryptedKeysNonces := make([]metabase.EncryptedKeyAndNonce, newObj.SegmentCount)

			newEncryptedMetadataKey := testrand.Bytes(32)
			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:                        newBucketName,
					ObjectStream:                     obj,
					NewSegmentKeys:                   newEncryptedKeysNonces,
					NewEncryptedObjectKey:            newObjectKey,
					NewEncryptedMetadataNonce:        storj.Nonce{},
					NewEncryptedMetadataEncryptedKey: newEncryptedMetadataKey,
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "EncryptedMetadataNonce and EncryptedMetadataEncryptedKey must always be set together",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(newObj),
				},
				Segments: metabasetest.SegmentsToRaw(segments),
			}.Check(ctx, t, db)
		})

		t.Run("invalid EncryptedMetadataEncryptedKey", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			numberOfSegments := 10
			newObjectKey := metabasetest.RandObjectKey()

			newObj, segments := metabasetest.CreateTestObject{
				CommitObject: &metabase.CommitObject{
					ObjectStream:         obj,
					SetEncryptedMetadata: true,
					EncryptedUserData:    metabasetest.RandEncryptedUserDataWithChecksum(),
				},
			}.Run(ctx, t, db, obj, byte(numberOfSegments))

			newEncryptedKeysNonces := make([]metabase.EncryptedKeyAndNonce, newObj.SegmentCount)
			newEncryptedMetadataKeyNonce := testrand.Nonce()

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:                        newBucketName,
					ObjectStream:                     obj,
					NewSegmentKeys:                   newEncryptedKeysNonces,
					NewEncryptedObjectKey:            newObjectKey,
					NewEncryptedMetadataNonce:        newEncryptedMetadataKeyNonce,
					NewEncryptedMetadataEncryptedKey: nil,
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "EncryptedMetadataNonce and EncryptedMetadataEncryptedKey must always be set together",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(newObj),
				},
				Segments: metabasetest.SegmentsToRaw(segments),
			}.Check(ctx, t, db)
		})

		t.Run("empty EncryptedMetadataEncryptedKey and EncryptedMetadataNonce", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:             newBucketName,
					ObjectStream:          obj,
					NewEncryptedObjectKey: metabase.ObjectKey("\x00"),
				},
				// validation pass without EncryptedMetadataEncryptedKey and EncryptedMetadataNonce
				ErrClass: &metabase.ErrObjectNotFound,
				ErrText:  "object not found",
			}.Check(ctx, t, db)

			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("existing object is overwritten", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			moveObjStream := metabasetest.RandObjectStream()
			initialObject := metabasetest.CreateObject(ctx, t, db, moveObjStream, 0)

			conflictObjStream := metabasetest.RandObjectStream()
			conflictObjStream.ProjectID = moveObjStream.ProjectID
			metabasetest.CreateObject(ctx, t, db, conflictObjStream, 0)

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:                        conflictObjStream.BucketName,
					ObjectStream:                     moveObjStream,
					NewEncryptedObjectKey:            conflictObjStream.ObjectKey,
					NewEncryptedMetadataNonce:        testrand.Nonce(),
					NewEncryptedMetadataEncryptedKey: testrand.Bytes(265),
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "EncryptedMetadataNonce and EncryptedMetadataEncryptedKey must be empty when EncryptedMetadata, EncryptedETag, and Checksum.EncryptedValue are empty",
			}.Check(ctx, t, db)

			now := time.Now()
			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:             conflictObjStream.BucketName,
					ObjectStream:          moveObjStream,
					NewEncryptedObjectKey: conflictObjStream.ObjectKey,
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					{
						ObjectStream: metabase.ObjectStream{
							ProjectID:  conflictObjStream.ProjectID,
							BucketName: conflictObjStream.BucketName,
							ObjectKey:  conflictObjStream.ObjectKey,
							StreamID:   initialObject.StreamID,
							Version:    0,
						},
						CreatedAt:  now,
						Status:     metabase.CommittedUnversioned,
						Encryption: initialObject.Encryption,
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("existing object is not overwritten, permission denied", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			moveObjStream := metabasetest.RandObjectStream()
			initialObject := metabasetest.CreateObject(ctx, t, db, moveObjStream, 0)

			conflictObjStream := metabasetest.RandObjectStream()
			conflictObjStream.ProjectID = moveObjStream.ProjectID
			conflictObject := metabasetest.CreateObject(ctx, t, db, conflictObjStream, 0)

			newNonce := testrand.Nonce()
			newMetadataKey := testrand.Bytes(265)

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:                        conflictObjStream.BucketName,
					ObjectStream:                     moveObjStream,
					NewEncryptedObjectKey:            conflictObjStream.ObjectKey,
					NewEncryptedMetadataNonce:        newNonce,
					NewEncryptedMetadataEncryptedKey: newMetadataKey,

					NewDisallowDelete: true,
				},
				ErrClass: &metabase.ErrPermissionDenied,
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(conflictObject),
					metabase.RawObject(initialObject),
				},
			}.Check(ctx, t, db)
		})

		t.Run("object does not exist", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			newObj := metabasetest.RandObjectStream()

			newEncryptedMetadataKeyNonce := testrand.Nonce()
			newEncryptedMetadataKey := testrand.Bytes(32)
			newEncryptedKeysNonces := make([]metabase.EncryptedKeyAndNonce, 10)
			newObjectKey := metabasetest.RandObjectKey()

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:                        newBucketName,
					ObjectStream:                     newObj,
					NewSegmentKeys:                   newEncryptedKeysNonces,
					NewEncryptedObjectKey:            newObjectKey,
					NewEncryptedMetadataNonce:        newEncryptedMetadataKeyNonce,
					NewEncryptedMetadataEncryptedKey: newEncryptedMetadataKey,
				},
				ErrClass: &metabase.ErrObjectNotFound,
				ErrText:  "object not found",
			}.Check(ctx, t, db)

			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("not enough segments", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			numberOfSegments := 10
			newObjectKey := metabasetest.RandObjectKey()

			newObj, _ := metabasetest.CreateTestObject{
				CommitObject: &metabase.CommitObject{
					ObjectStream:      obj,
					EncryptedUserData: metabasetest.RandEncryptedUserDataWithChecksum(),
				},
			}.Run(ctx, t, db, obj, byte(numberOfSegments))

			newEncryptedMetadataKeyNonce := testrand.Nonce()
			newEncryptedMetadataKey := testrand.Bytes(32)
			newEncryptedKeysNonces := make([]metabase.EncryptedKeyAndNonce, newObj.SegmentCount-1)
			expectedEncryptedSize := 1060
			expectedSegments := make([]metabase.RawSegment, newObj.SegmentCount)

			for i := 0; i < int(newObj.SegmentCount-1); i++ {
				newEncryptedKeysNonces[i] = metabase.EncryptedKeyAndNonce{
					Position:          metabase.SegmentPosition{Index: uint32(i)},
					EncryptedKeyNonce: testrand.Nonce().Bytes(),
					EncryptedKey:      testrand.Bytes(32),
				}

				expectedSegments[i] = metabasetest.DefaultRawSegment(newObj.ObjectStream, metabase.SegmentPosition{Index: uint32(i)})
				expectedSegments[i].EncryptedKeyNonce = newEncryptedKeysNonces[i].EncryptedKeyNonce
				expectedSegments[i].EncryptedKey = newEncryptedKeysNonces[i].EncryptedKey
				expectedSegments[i].PlainOffset = int64(int32(i) * expectedSegments[i].PlainSize)
				expectedSegments[i].EncryptedSize = int32(expectedEncryptedSize)
			}

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:                        newBucketName,
					ObjectStream:                     obj,
					NewSegmentKeys:                   newEncryptedKeysNonces,
					NewEncryptedObjectKey:            newObjectKey,
					NewEncryptedMetadataNonce:        newEncryptedMetadataKeyNonce,
					NewEncryptedMetadataEncryptedKey: newEncryptedMetadataKey,
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "wrong number of segments keys received (received 9, need 10)",
			}.Check(ctx, t, db)
		})

		t.Run("wrong segment indexes", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			numberOfSegments := 10
			newObjectKey := metabasetest.RandObjectKey()

			newObj, _ := metabasetest.CreateTestObject{
				CommitObject: &metabase.CommitObject{
					ObjectStream:         obj,
					SetEncryptedMetadata: true,
					EncryptedUserData:    metabasetest.RandEncryptedUserDataWithChecksum(),
				},
			}.Run(ctx, t, db, obj, byte(numberOfSegments))

			newEncryptedMetadataKeyNonce := testrand.Nonce()
			newEncryptedMetadataKey := testrand.Bytes(32)
			newEncryptedKeysNonces := make([]metabase.EncryptedKeyAndNonce, newObj.SegmentCount)
			expectedEncryptedSize := 1060
			expectedSegments := make([]metabase.RawSegment, newObj.SegmentCount)

			for i := 0; i < int(newObj.SegmentCount); i++ {
				newEncryptedKeysNonces[i] = metabase.EncryptedKeyAndNonce{
					Position:          metabase.SegmentPosition{Index: uint32(i + 5)},
					EncryptedKeyNonce: testrand.Nonce().Bytes(),
					EncryptedKey:      testrand.Bytes(32),
				}

				expectedSegments[i] = metabasetest.DefaultRawSegment(newObj.ObjectStream, metabase.SegmentPosition{Index: uint32(i)})
				expectedSegments[i].EncryptedKeyNonce = newEncryptedKeysNonces[i].EncryptedKeyNonce
				expectedSegments[i].EncryptedKey = newEncryptedKeysNonces[i].EncryptedKey
				expectedSegments[i].PlainOffset = int64(int32(i) * expectedSegments[i].PlainSize)
				expectedSegments[i].EncryptedSize = int32(expectedEncryptedSize)
			}

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:                        newBucketName,
					ObjectStream:                     obj,
					NewSegmentKeys:                   newEncryptedKeysNonces,
					NewEncryptedObjectKey:            newObjectKey,
					NewEncryptedMetadataNonce:        newEncryptedMetadataKeyNonce,
					NewEncryptedMetadataEncryptedKey: newEncryptedMetadataKey,
				},
				ErrClass: &metabase.Error,
				ErrText:  "segment is missing",
			}.Check(ctx, t, db)
		})

		// Assert that an error occurs when  a new object is put at the key (different stream_id)
		// between BeginMoveObject and FinishMoveObject,
		t.Run("source object changed", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			newObj, newSegments := metabasetest.CreateTestObject{
				CommitObject: &metabase.CommitObject{
					ObjectStream:         obj,
					SetEncryptedMetadata: true,
					EncryptedUserData:    metabasetest.RandEncryptedUserDataWithChecksum(),
				},
			}.Run(ctx, t, db, obj, 2)

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket: newBucketName,
					ObjectStream: metabase.ObjectStream{
						ProjectID:  newObj.ProjectID,
						BucketName: newObj.BucketName,
						ObjectKey:  newObj.ObjectKey,
						Version:    newObj.Version,
						StreamID:   testrand.UUID(),
					},
					NewSegmentKeys: []metabase.EncryptedKeyAndNonce{
						metabasetest.RandEncryptedKeyAndNonce(0),
						metabasetest.RandEncryptedKeyAndNonce(1),
					},
					NewEncryptedObjectKey:            metabasetest.RandObjectKey(),
					NewEncryptedMetadataNonce:        testrand.Nonce(),
					NewEncryptedMetadataEncryptedKey: testrand.Bytes(32),
				},
				ErrClass: &metabase.ErrObjectNotFound,
				ErrText:  "object was changed during move",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects:  []metabase.RawObject{metabase.RawObject(newObj)},
				Segments: metabasetest.SegmentsToRaw(newSegments),
			}.Check(ctx, t, db)
		})

		t.Run("finish move object", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			expectedRawObjects := []metabase.RawObject{}
			expectedRawSegments := []metabase.RawSegment{}

			for _, expectedVersion := range []metabase.Version{1, 2, 3, 11} {
				obj := metabasetest.RandObjectStream()
				obj.Version = expectedVersion

				userData := metabasetest.RandEncryptedUserDataWithChecksum()

				object, segments := metabasetest.CreateTestObject{
					CommitObject: &metabase.CommitObject{
						ObjectStream:         obj,
						EncryptedUserData:    userData,
						SetEncryptedMetadata: true,
					},
				}.Run(ctx, t, db, obj, 10)

				newEncryptedKeysNonces := make([]metabase.EncryptedKeyAndNonce, object.SegmentCount)

				for i, segment := range segments {

					newEncryptedKeysNonces[i] = metabase.EncryptedKeyAndNonce{
						Position:          segment.Position,
						EncryptedKeyNonce: testrand.Nonce().Bytes(),
						EncryptedKey:      testrand.Bytes(32),
					}

					segment.EncryptedKey = newEncryptedKeysNonces[i].EncryptedKey
					segment.EncryptedKeyNonce = newEncryptedKeysNonces[i].EncryptedKeyNonce
					expectedRawSegments = append(expectedRawSegments, metabase.RawSegment(segment))
				}

				newObjectKey := metabasetest.RandObjectKey()
				newEncryptedMetadataEncryptedKey := testrand.Bytes(32)
				newEncryptedMetadataNonce := testrand.Nonce()

				metabasetest.FinishMoveObject{
					Opts: metabase.FinishMoveObject{
						NewBucket:                        newBucketName,
						ObjectStream:                     obj,
						NewSegmentKeys:                   newEncryptedKeysNonces,
						NewEncryptedObjectKey:            newObjectKey,
						NewEncryptedMetadataEncryptedKey: newEncryptedMetadataEncryptedKey,
						NewEncryptedMetadataNonce:        newEncryptedMetadataNonce,
					},
					ErrText: "",
				}.Check(ctx, t, db)

				object.ObjectKey = newObjectKey
				object.BucketName = newBucketName
				object.Version = 0
				object.EncryptedMetadataEncryptedKey = newEncryptedMetadataEncryptedKey
				object.EncryptedMetadataNonce = newEncryptedMetadataNonce.Bytes()

				expectedRawObjects = append(expectedRawObjects, metabase.RawObject(object))
			}

			metabasetest.Verify{
				Objects:  expectedRawObjects,
				Segments: expectedRawSegments,
			}.Check(ctx, t, db)
		})

		t.Run("finish move object with empty metadata, key, nonce object", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			numberOfSegments := 10
			newObjectKey := metabasetest.RandObjectKey()

			newObj, _ := metabasetest.CreateTestObject{
				CommitObject: &metabase.CommitObject{
					ObjectStream: obj,
				},
			}.Run(ctx, t, db, obj, byte(numberOfSegments))

			newEncryptedKeysNonces := make([]metabase.EncryptedKeyAndNonce, newObj.SegmentCount)
			expectedEncryptedSize := 1060
			expectedSegments := make([]metabase.RawSegment, newObj.SegmentCount)

			for i := 0; i < int(newObj.SegmentCount); i++ {
				newEncryptedKeysNonces[i] = metabase.EncryptedKeyAndNonce{
					Position:          metabase.SegmentPosition{Index: uint32(i)},
					EncryptedKeyNonce: nil,
					EncryptedKey:      nil,
				}

				expectedSegments[i] = metabasetest.DefaultRawSegment(newObj.ObjectStream, metabase.SegmentPosition{Index: uint32(i)})
				expectedSegments[i].EncryptedKeyNonce = nil
				expectedSegments[i].EncryptedKey = nil
				expectedSegments[i].PlainOffset = int64(int32(i) * expectedSegments[i].PlainSize)
				expectedSegments[i].EncryptedSize = int32(expectedEncryptedSize)
			}

			newEncryptedMetadataKeyNonce := testrand.Nonce()
			newEncryptedMetadataKey := testrand.Bytes(32)
			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:                        newBucketName,
					ObjectStream:                     obj,
					NewSegmentKeys:                   newEncryptedKeysNonces,
					NewEncryptedObjectKey:            newObjectKey,
					NewEncryptedMetadataNonce:        newEncryptedMetadataKeyNonce,
					NewEncryptedMetadataEncryptedKey: newEncryptedMetadataKey,
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "EncryptedMetadataNonce and EncryptedMetadataEncryptedKey must be empty when EncryptedMetadata, EncryptedETag, and Checksum.EncryptedValue are empty",
			}.Check(ctx, t, db)

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					NewBucket:             newBucketName,
					ObjectStream:          obj,
					NewSegmentKeys:        newEncryptedKeysNonces,
					NewEncryptedObjectKey: newObjectKey,
				},
			}.Check(ctx, t, db)

			newObj.ObjectKey = newObjectKey
			newObj.BucketName = newBucketName
			newObj.Version = 0

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(newObj),
				},
				Segments: expectedSegments,
			}.Check(ctx, t, db)
		})

		t.Run("finish move object - different versions reject when NewDisallowDelete", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			committedTargetStreams := []metabase.ObjectStream{}
			obj := metabasetest.RandObjectStream()
			for _, version := range []metabase.Version{1, 2} {
				obj.Version = version
				object, _ := metabasetest.CreateTestObject{}.Run(ctx, t, db, obj, 1)
				committedTargetStreams = append(committedTargetStreams, object.ObjectStream)
			}

			sourceStream := metabasetest.RandObjectStream()
			sourceStream.ProjectID = obj.ProjectID
			_, _ = metabasetest.CreateTestObject{}.Run(ctx, t, db, sourceStream, 1)

			// it's not possible to move if under location were we have committed version
			for _, targetStream := range committedTargetStreams {
				metabasetest.FinishMoveObject{
					Opts: metabase.FinishMoveObject{
						ObjectStream:          sourceStream,
						NewBucket:             targetStream.BucketName,
						NewEncryptedObjectKey: targetStream.ObjectKey,

						NewDisallowDelete: true,
					},
					ErrClass: &metabase.ErrPermissionDenied,
				}.Check(ctx, t, db)
			}
		})

		t.Run("finish move object - target pending object", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			obj := metabasetest.RandObjectStream()

			metabasetest.CreatePendingObject(ctx, t, db, obj, 1)

			sourceStream := metabasetest.RandObjectStream()
			sourceStream.ProjectID = obj.ProjectID
			_, _ = metabasetest.CreateTestObject{}.Run(ctx, t, db, sourceStream, 0)

			// it's possible to move if under location were we have only pending version
			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          sourceStream,
					NewBucket:             obj.BucketName,
					NewEncryptedObjectKey: obj.ObjectKey,
				},
			}.Check(ctx, t, db)
		})

		t.Run("versioned targets unversioned and versioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			obj := metabasetest.RandObjectStream()
			obj.Version = 12000
			unversionedObject := metabasetest.CreateObject(ctx, t, db, obj, 0)
			obj.Version = 13000
			versionedObject := metabasetest.CreateObjectVersioned(ctx, t, db, obj, 0)

			sourceStream := metabasetest.RandObjectStream()
			sourceStream.ProjectID = obj.ProjectID
			sourceObject := metabasetest.CreateObject(ctx, t, db, sourceStream, 0)

			movedObject := sourceObject
			movedObject.ObjectStream.ProjectID = obj.ProjectID
			movedObject.ObjectStream.BucketName = obj.BucketName
			movedObject.ObjectStream.ObjectKey = obj.ObjectKey
			movedObject.ObjectStream.Version = 0
			movedObject.Status = metabase.CommittedVersioned

			// versioned copy should leave everything else as is
			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          sourceStream,
					NewBucket:             obj.BucketName,
					NewEncryptedObjectKey: obj.ObjectKey,

					NewVersioned: true,
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(unversionedObject),
					metabase.RawObject(versionedObject),
					metabase.RawObject(movedObject),
				},
			}.Check(ctx, t, db)
		})

		t.Run("unversioned targets unversioned and versioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			obj := metabasetest.RandObjectStream()
			obj.Version = 12000
			metabasetest.CreateObject(ctx, t, db, obj, 0)
			obj.Version = 13000
			versionedObject := metabasetest.CreateObjectVersioned(ctx, t, db, obj, 0)

			sourceStream := metabasetest.RandObjectStream()
			sourceStream.ProjectID = obj.ProjectID
			sourceObject := metabasetest.CreateObject(ctx, t, db, sourceStream, 0)

			movedObject := sourceObject
			movedObject.ObjectStream.ProjectID = obj.ProjectID
			movedObject.ObjectStream.BucketName = obj.BucketName
			movedObject.ObjectStream.ObjectKey = obj.ObjectKey
			movedObject.ObjectStream.Version = 0
			movedObject.Status = metabase.CommittedUnversioned

			// unversioned copy should only delete the unversioned object
			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          sourceStream,
					NewBucket:             obj.BucketName,
					NewEncryptedObjectKey: obj.ObjectKey,
					NewVersioned:          false,
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(versionedObject),
					metabase.RawObject(movedObject),
				},
			}.Check(ctx, t, db)
		})

		t.Run("unversioned delete marker targets unversioned and versioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			obj := metabasetest.RandObjectStream()
			obj.Version = 12000
			unversionedObject := metabasetest.CreateObject(ctx, t, db, obj, 0)
			obj.Version = 13000
			versionedObject := metabasetest.CreateObjectVersioned(ctx, t, db, obj, 0)

			sourceStream := metabasetest.RandObjectStream()
			sourceStream.ProjectID = obj.ProjectID
			sourceObject := metabasetest.CreateObject(ctx, t, db, sourceStream, 0)

			deletionResult := metabasetest.DeleteObjectLastCommitted{
				Opts: metabase.DeleteObjectLastCommitted{
					ObjectLocation: sourceObject.Location(),
					Suspended:      true,
				},
				Result: metabase.DeleteObjectResult{
					Removed: []metabase.Object{sourceObject},
					Markers: []metabase.Object{
						{
							ObjectStream: metabase.ObjectStream{
								ProjectID:  sourceObject.ProjectID,
								BucketName: sourceObject.BucketName,
								ObjectKey:  sourceObject.ObjectKey,
								StreamID:   sourceStream.StreamID,
								Version:    0,
							},
							Status:    metabase.DeleteMarkerUnversioned,
							CreatedAt: time.Now(),
						},
					},
				},
			}.Check(ctx, t, db)

			// move of delete marker should fail
			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          deletionResult.Markers[0].ObjectStream,
					NewBucket:             obj.BucketName,
					NewEncryptedObjectKey: obj.ObjectKey,

					NewVersioned: false,
				},
				ErrClass: &metabase.ErrMethodNotAllowed,
				ErrText:  "moving delete marker is not allowed",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(unversionedObject),
					metabase.RawObject(versionedObject),
					metabase.RawObject(deletionResult.Markers[0]),
				},
			}.Check(ctx, t, db)
		})

		t.Run("versioned delete marker targets unversioned and versioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			obj := metabasetest.RandObjectStream()
			obj.Version = 12000
			unversionedObject := metabasetest.CreateObject(ctx, t, db, obj, 0)
			obj.Version = 13000
			versionedObject := metabasetest.CreateObjectVersioned(ctx, t, db, obj, 0)

			sourceStream := metabasetest.RandObjectStream()
			sourceStream.ProjectID = obj.ProjectID
			sourceStream.Version = 13001
			sourceObject := metabasetest.CreateObjectVersioned(ctx, t, db, sourceStream, 0)

			deletionResult := metabasetest.DeleteObjectLastCommitted{
				Opts: metabase.DeleteObjectLastCommitted{
					ObjectLocation: sourceObject.Location(),
					Versioned:      true,
				},
				Result: metabase.DeleteObjectResult{
					Markers: []metabase.Object{
						{
							ObjectStream: metabase.ObjectStream{
								ProjectID:  sourceObject.ProjectID,
								BucketName: sourceObject.BucketName,
								ObjectKey:  sourceObject.ObjectKey,
								StreamID:   sourceStream.StreamID,
								Version:    0,
							},
							Status:    metabase.DeleteMarkerVersioned,
							CreatedAt: time.Now(),
						},
					},
				},
			}.Check(ctx, t, db)

			// copy of delete marker should fail
			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          deletionResult.Markers[0].ObjectStream,
					NewBucket:             obj.BucketName,
					NewEncryptedObjectKey: obj.ObjectKey,

					NewVersioned: true,
				},
				ErrClass: &metabase.ErrMethodNotAllowed,
				ErrText:  "moving delete marker is not allowed",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(deletionResult.Markers[0]),
					metabase.RawObject(sourceObject),
					metabase.RawObject(unversionedObject),
					metabase.RawObject(versionedObject),
				},
			}.Check(ctx, t, db)
		})

		t.Run("move with TTL and retention", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			now := time.Now()
			nowPlusHour := now.Add(time.Hour)

			unversionedObject := metabasetest.CreateExpiredObject(ctx, t, db, metabasetest.RandObjectStream(), 0, nowPlusHour)

			moveOpts := metabase.FinishMoveObject{
				ObjectStream:          unversionedObject.ObjectStream,
				NewBucket:             unversionedObject.BucketName,
				NewEncryptedObjectKey: metabase.ObjectKey("new key"),

				NewDisallowDelete: true,

				NewVersioned: true,

				Retention: metabase.Retention{
					Mode:        storj.ComplianceMode,
					RetainUntil: now,
				},
			}

			errText := "Object Lock settings must not be placed on an object with an expiration date"

			metabasetest.FinishMoveObject{
				Opts:     moveOpts,
				ErrClass: &metabase.ErrObjectExpiration,
				ErrText:  errText,
			}.Check(ctx, t, db)

			moveOpts.LegalHold = true
			metabasetest.FinishMoveObject{
				Opts:     moveOpts,
				ErrClass: &metabase.ErrObjectExpiration,
				ErrText:  errText,
			}.Check(ctx, t, db)

			moveOpts.Retention = metabase.Retention{}
			metabasetest.FinishMoveObject{
				Opts:     moveOpts,
				ErrClass: &metabase.ErrObjectExpiration,
				ErrText:  errText,
			}.Check(ctx, t, db)
		})

		t.Run("move unversioned without version and with retention", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			unversionedObject := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 0)

			moveOpts := metabase.FinishMoveObject{
				ObjectStream:          unversionedObject.ObjectStream,
				NewBucket:             unversionedObject.BucketName,
				NewEncryptedObjectKey: metabase.ObjectKey("new key"),

				NewDisallowDelete: true,

				NewVersioned: false,

				Retention: metabase.Retention{
					Mode:        storj.ComplianceMode,
					RetainUntil: time.Date(1912, time.April, 15, 0, 0, 0, 0, time.UTC),
				},
			}

			errText := "Object Lock settings must not be placed on unversioned objects"

			metabasetest.FinishMoveObject{
				Opts:     moveOpts,
				ErrClass: &metabase.ErrObjectStatus,
				ErrText:  errText,
			}.Check(ctx, t, db)

			moveOpts.LegalHold = true
			metabasetest.FinishMoveObject{
				Opts:     moveOpts,
				ErrClass: &metabase.ErrObjectStatus,
				ErrText:  errText,
			}.Check(ctx, t, db)

			moveOpts.Retention = metabase.Retention{}
			metabasetest.FinishMoveObject{
				Opts:     moveOpts,
				ErrClass: &metabase.ErrObjectStatus,
				ErrText:  errText,
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(unversionedObject),
				},
			}.Check(ctx, t, db)
		})

		t.Run("move versioned without version and with retention", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			obj := metabasetest.RandObjectStream()
			obj.Version = metabase.DefaultVersion
			obj1 := metabasetest.CreateObject(ctx, t, db, obj, 0)
			obj.Version = 2
			obj2 := metabasetest.CreateObjectVersioned(ctx, t, db, obj, 0)
			obj.Version = 3
			obj3 := metabasetest.CreateObjectVersioned(ctx, t, db, obj, 0)

			moveOpts := metabase.FinishMoveObject{
				ObjectStream:          obj2.ObjectStream,
				NewBucket:             obj2.BucketName,
				NewEncryptedObjectKey: metabase.ObjectKey("new key"),

				NewDisallowDelete: true,

				NewVersioned: false,

				Retention: metabase.Retention{
					Mode:        storj.ComplianceMode,
					RetainUntil: time.Date(1912, time.April, 15, 0, 0, 0, 0, time.UTC),
				},
			}

			errText := "Object Lock settings must not be placed on unversioned objects"

			metabasetest.FinishMoveObject{
				Opts:     moveOpts,
				ErrClass: &metabase.ErrObjectStatus,
				ErrText:  errText,
			}.Check(ctx, t, db)

			moveOpts.LegalHold = true
			metabasetest.FinishMoveObject{
				Opts:     moveOpts,
				ErrClass: &metabase.ErrObjectStatus,
				ErrText:  errText,
			}.Check(ctx, t, db)

			moveOpts.Retention = metabase.Retention{}
			metabasetest.FinishMoveObject{
				Opts:     moveOpts,
				ErrClass: &metabase.ErrObjectStatus,
				ErrText:  errText,
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(obj1),
					metabase.RawObject(obj2),
					metabase.RawObject(obj3),
				},
			}.Check(ctx, t, db)
		})

		t.Run("move unversioned with version and with retention", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			unversionedObject := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 0)

			expectedRetention := metabase.Retention{
				Mode:        storj.ComplianceMode,
				RetainUntil: time.Date(1912, time.April, 15, 0, 0, 0, 0, time.UTC),
			}
			const expectedLegalHold = true

			newEncryptedObjectKey := metabase.ObjectKey("new key")

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          unversionedObject.ObjectStream,
					NewBucket:             unversionedObject.BucketName,
					NewEncryptedObjectKey: newEncryptedObjectKey,

					NewDisallowDelete: true,

					NewVersioned: true,

					Retention: expectedRetention,
					LegalHold: expectedLegalHold,
				},
			}.Check(ctx, t, db)

			unversionedObject.ObjectKey = newEncryptedObjectKey
			unversionedObject.Version = 0
			unversionedObject.Status = metabase.CommittedVersioned
			unversionedObject.Retention = expectedRetention
			unversionedObject.LegalHold = expectedLegalHold

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(unversionedObject),
				},
			}.Check(ctx, t, db)
		})

		t.Run("move versioned with version and with retention", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			obj := metabasetest.RandObjectStream()
			obj.Version = metabase.DefaultVersion
			obj1 := metabasetest.CreateObject(ctx, t, db, obj, 0)
			obj.Version = 2
			obj2 := metabasetest.CreateObjectVersioned(ctx, t, db, obj, 0)
			obj.Version = 3
			obj3 := metabasetest.CreateObjectVersioned(ctx, t, db, obj, 0)

			expectedRetention := metabase.Retention{
				Mode:        storj.ComplianceMode,
				RetainUntil: time.Date(1912, time.April, 15, 0, 0, 0, 0, time.UTC),
			}
			const expectedLegalHold = true

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          obj2.ObjectStream,
					NewBucket:             obj2.BucketName,
					NewEncryptedObjectKey: obj2.ObjectKey,

					NewDisallowDelete: true,

					NewVersioned: true,

					Retention: expectedRetention,
					LegalHold: expectedLegalHold,
				},
			}.Check(ctx, t, db)

			obj2.Version = 0
			obj2.Retention = expectedRetention
			obj2.LegalHold = expectedLegalHold

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(obj1),
					metabase.RawObject(obj2),
					metabase.RawObject(obj3),
				},
			}.Check(ctx, t, db)
		})

		t.Run("attempt to move locked object", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			now := time.Now()
			nowPlusHour := time.Now().Add(time.Hour)

			withCurrentLock, _ := metabasetest.CreateObjectWithRetention(ctx, t, db, metabasetest.RandObjectStream(), 0, metabase.Retention{
				Mode:        storj.ComplianceMode,
				RetainUntil: nowPlusHour,
			})
			withExpiredLock, _ := metabasetest.CreateObjectWithRetention(ctx, t, db, metabasetest.RandObjectStream(), 0, metabase.Retention{
				Mode:        storj.GovernanceMode,
				RetainUntil: now,
			})
			withLegalHold := metabasetest.CreateObjectWithRetentionAndLegalHold(ctx, t, db, metabasetest.RandObjectStream(), metabase.Retention{}, true)

			newEncryptedObjectKey := metabase.ObjectKey("new key")

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          withExpiredLock.ObjectStream,
					NewBucket:             withExpiredLock.BucketName,
					NewEncryptedObjectKey: newEncryptedObjectKey,

					NewDisallowDelete: true,
				},
			}.Check(ctx, t, db)

			withExpiredLock.ObjectKey = newEncryptedObjectKey
			withExpiredLock.Version = 0
			withExpiredLock.Retention = metabase.Retention{}

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          withCurrentLock.ObjectStream,
					NewBucket:             withCurrentLock.BucketName,
					NewEncryptedObjectKey: newEncryptedObjectKey,

					NewDisallowDelete: true,

					NewVersioned: true,

					Retention: metabase.Retention{
						Mode:        storj.ComplianceMode,
						RetainUntil: time.Date(1912, time.April, 15, 0, 0, 0, 0, time.UTC),
					},
				},
				ErrClass: &metabase.ErrObjectLock,
				ErrText:  "object is protected by a retention period",
			}.Check(ctx, t, db)

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          withLegalHold.ObjectStream,
					NewBucket:             withLegalHold.BucketName,
					NewEncryptedObjectKey: newEncryptedObjectKey,

					NewDisallowDelete: true,

					NewVersioned: true,

					Retention: metabase.Retention{
						Mode:        storj.GovernanceMode,
						RetainUntil: time.Date(1912, time.April, 15, 0, 0, 0, 0, time.UTC),
					},
					LegalHold: false,
				},
				ErrClass: &metabase.ErrObjectLock,
				ErrText:  "object is protected by a legal hold",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(withCurrentLock),
					metabase.RawObject(withExpiredLock),
					metabase.RawObject(withLegalHold),
				},
			}.Check(ctx, t, db)
		})

		t.Run("move to same location", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			moveObjStream := metabasetest.RandObjectStream()
			originalObject := metabasetest.CreateObject(ctx, t, db, moveObjStream, 3)

			newEncryptedKeysNonces := make([]metabase.EncryptedKeyAndNonce, 3)
			for i := range int(originalObject.SegmentCount) {
				newEncryptedKeysNonces[i] = metabase.EncryptedKeyAndNonce{
					Position:          metabase.SegmentPosition{Index: uint32(i)},
					EncryptedKeyNonce: testrand.Nonce().Bytes(),
					EncryptedKey:      testrand.Bytes(32),
				}
			}

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          moveObjStream,
					NewBucket:             moveObjStream.BucketName,
					NewSegmentKeys:        newEncryptedKeysNonces,
					NewEncryptedObjectKey: moveObjStream.ObjectKey,
				},
			}.Check(ctx, t, db)

			movedObject := originalObject
			movedObject.Version = 0

			expectedSegments := make([]metabase.RawSegment, 3)
			for i := range int(originalObject.SegmentCount) {
				expectedSegments[i] = metabasetest.DefaultRawSegment(movedObject.ObjectStream, metabase.SegmentPosition{Index: uint32(i)})
				expectedSegments[i].EncryptedKey = newEncryptedKeysNonces[i].EncryptedKey
				expectedSegments[i].EncryptedKeyNonce = newEncryptedKeysNonces[i].EncryptedKeyNonce
				expectedSegments[i].PlainOffset = int64(int32(i) * expectedSegments[i].PlainSize)
			}

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(movedObject),
				},
				Segments: expectedSegments,
			}.Check(ctx, t, db)
		})

		t.Run("move to same location unversioned to versioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			moveObjStream := metabasetest.RandObjectStream()
			originalObject := metabasetest.CreateObject(ctx, t, db, moveObjStream, 3)

			newEncryptedKeysNonces := make([]metabase.EncryptedKeyAndNonce, 3)
			for i := range int(originalObject.SegmentCount) {
				newEncryptedKeysNonces[i] = metabase.EncryptedKeyAndNonce{
					Position:          metabase.SegmentPosition{Index: uint32(i)},
					EncryptedKeyNonce: testrand.Nonce().Bytes(),
					EncryptedKey:      testrand.Bytes(32),
				}
			}

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          moveObjStream,
					NewBucket:             moveObjStream.BucketName,
					NewSegmentKeys:        newEncryptedKeysNonces,
					NewEncryptedObjectKey: moveObjStream.ObjectKey,
					NewVersioned:          true,
				},
			}.Check(ctx, t, db)

			movedObject := originalObject
			movedObject.Version = 0
			movedObject.Status = metabase.CommittedVersioned

			expectedSegments := make([]metabase.RawSegment, 3)
			for i := range int(originalObject.SegmentCount) {
				expectedSegments[i] = metabasetest.DefaultRawSegment(movedObject.ObjectStream, metabase.SegmentPosition{Index: uint32(i)})
				expectedSegments[i].EncryptedKey = newEncryptedKeysNonces[i].EncryptedKey
				expectedSegments[i].EncryptedKeyNonce = newEncryptedKeysNonces[i].EncryptedKeyNonce
				expectedSegments[i].PlainOffset = int64(int32(i) * expectedSegments[i].PlainSize)
			}

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(movedObject),
				},
				Segments: expectedSegments,
			}.Check(ctx, t, db)
		})

		t.Run("move to same location versioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			moveObjStream := metabasetest.RandObjectStream()
			moveObjStream.Version = 12000

			originalObject := metabasetest.CreateObjectVersioned(ctx, t, db, moveObjStream, 3)

			newEncryptedKeysNonces := make([]metabase.EncryptedKeyAndNonce, 3)
			for i := range int(originalObject.SegmentCount) {
				newEncryptedKeysNonces[i] = metabase.EncryptedKeyAndNonce{
					Position:          metabase.SegmentPosition{Index: uint32(i)},
					EncryptedKeyNonce: testrand.Nonce().Bytes(),
					EncryptedKey:      testrand.Bytes(32),
				}
			}

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          moveObjStream,
					NewBucket:             moveObjStream.BucketName,
					NewSegmentKeys:        newEncryptedKeysNonces,
					NewEncryptedObjectKey: moveObjStream.ObjectKey,
					NewVersioned:          true,
				},
			}.Check(ctx, t, db)

			// Verify the version changed after the move.
			moved, err := db.GetObjectLastCommitted(ctx, metabase.GetObjectLastCommitted{
				ObjectLocation: moveObjStream.Location(),
			})
			require.NoError(t, err)
			require.NotEqual(t, originalObject.Version, moved.Version)

			expectedSegments := make([]metabase.RawSegment, 3)
			for i := range int(originalObject.SegmentCount) {
				expectedSegments[i] = metabasetest.DefaultRawSegment(moved.ObjectStream, metabase.SegmentPosition{Index: uint32(i)})
				expectedSegments[i].EncryptedKey = newEncryptedKeysNonces[i].EncryptedKey
				expectedSegments[i].EncryptedKeyNonce = newEncryptedKeysNonces[i].EncryptedKeyNonce
				expectedSegments[i].PlainOffset = int64(int32(i) * expectedSegments[i].PlainSize)
			}

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(moved),
				},
				Segments: expectedSegments,
			}.Check(ctx, t, db)
		})

		t.Run("move to same location with metadata", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			moveObjStream := metabasetest.RandObjectStream()

			originalObject, segments := metabasetest.CreateTestObject{
				CommitObject: &metabase.CommitObject{
					ObjectStream:         moveObjStream,
					SetEncryptedMetadata: true,
					EncryptedUserData:    metabasetest.RandEncryptedUserData(),
				},
			}.Run(ctx, t, db, moveObjStream, 3)

			newEncryptedKeysNonces := make([]metabase.EncryptedKeyAndNonce, 3)
			for i := range int(originalObject.SegmentCount) {
				newEncryptedKeysNonces[i] = metabase.EncryptedKeyAndNonce{
					Position:          metabase.SegmentPosition{Index: uint32(i)},
					EncryptedKeyNonce: testrand.Nonce().Bytes(),
					EncryptedKey:      testrand.Bytes(32),
				}
			}

			newMetadataNonce := testrand.Nonce()
			newMetadataKey := testrand.Bytes(32)

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:                     moveObjStream,
					NewBucket:                        moveObjStream.BucketName,
					NewSegmentKeys:                   newEncryptedKeysNonces,
					NewEncryptedObjectKey:            moveObjStream.ObjectKey,
					NewEncryptedMetadataNonce:        newMetadataNonce,
					NewEncryptedMetadataEncryptedKey: newMetadataKey,
				},
			}.Check(ctx, t, db)

			movedObject := originalObject
			movedObject.Version = 0
			movedObject.EncryptedMetadataNonce = newMetadataNonce.Bytes()
			movedObject.EncryptedMetadataEncryptedKey = newMetadataKey

			for i := range segments {
				segments[i].EncryptedKey = newEncryptedKeysNonces[i].EncryptedKey
				segments[i].EncryptedKeyNonce = newEncryptedKeysNonces[i].EncryptedKeyNonce
			}

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(movedObject),
				},
				Segments: metabasetest.SegmentsToRaw(segments),
			}.Check(ctx, t, db)
		})

		t.Run("move to same location with retention", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			moveObjStream := metabasetest.RandObjectStream()
			originalObject := metabasetest.CreateObject(ctx, t, db, moveObjStream, 0)

			expectedRetention := metabase.Retention{
				Mode:        storj.ComplianceMode,
				RetainUntil: time.Date(1912, time.April, 15, 0, 0, 0, 0, time.UTC),
			}

			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          moveObjStream,
					NewBucket:             moveObjStream.BucketName,
					NewEncryptedObjectKey: moveObjStream.ObjectKey,
					NewVersioned:          true,
					NewDisallowDelete:     true,
					Retention:             expectedRetention,
					LegalHold:             true,
				},
			}.Check(ctx, t, db)

			movedObject := originalObject
			movedObject.Version = 0
			movedObject.Status = metabase.CommittedVersioned
			movedObject.Retention = expectedRetention
			movedObject.LegalHold = true

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(movedObject),
				},
			}.Check(ctx, t, db)
		})

		t.Run("move to same location preserves other versions", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			objStream := metabasetest.RandObjectStream()
			objStream.Version = 12000
			unversionedObject := metabasetest.CreateObject(ctx, t, db, objStream, 0)
			objStream.Version = 13000
			versionedObject := metabasetest.CreateObjectVersioned(ctx, t, db, objStream, 0)

			// move the unversioned object to the same location as versioned
			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          unversionedObject.ObjectStream,
					NewBucket:             unversionedObject.BucketName,
					NewEncryptedObjectKey: unversionedObject.ObjectKey,
				},
			}.Check(ctx, t, db)

			movedObject := unversionedObject
			movedObject.Version = 0

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(versionedObject),
					metabase.RawObject(movedObject),
				},
			}.Check(ctx, t, db)
		})

		t.Run("move to same location with disallow delete", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			moveObjStream := metabasetest.RandObjectStream()
			originalObject := metabasetest.CreateObject(ctx, t, db, moveObjStream, 0)

			// NewDisallowDelete should succeed when moving to same location
			// because there's no "other" object to delete — we're updating in place.
			metabasetest.FinishMoveObject{
				Opts: metabase.FinishMoveObject{
					ObjectStream:          moveObjStream,
					NewBucket:             moveObjStream.BucketName,
					NewEncryptedObjectKey: moveObjStream.ObjectKey,
					NewDisallowDelete:     true,
				},
			}.Check(ctx, t, db)

			movedObject := originalObject
			movedObject.Version = 0

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(movedObject),
				},
			}.Check(ctx, t, db)
		})
	}, metabasetest.WithTimestampVersioning)
}

func TestFinishMoveObject_Encoding(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		testObjectEncoding(ctx, t, db, func(t *testing.T, testCase objectEncodingTestCase) metabase.ObjectStream {
			objStream := metabasetest.RandObjectStream()

			metabasetest.CreateTestObject{
				CommitObject: &metabase.CommitObject{
					ObjectStream:         objStream,
					EncryptedUserData:    testCase.userData,
					SetEncryptedMetadata: true,
				},
			}.Run(ctx, t, db, objStream, 0)

			newObjStream := objStream
			newObjStream.BucketName = metabase.BucketName(testrand.BucketName())
			newObjStream.ObjectKey = metabasetest.RandObjectKey()
			newObjStream.Version = 1

			err := db.FinishMoveObject(ctx, metabase.FinishMoveObject{
				ObjectStream:                     objStream,
				NewBucket:                        newObjStream.BucketName,
				NewEncryptedObjectKey:            newObjStream.ObjectKey,
				NewEncryptedMetadataEncryptedKey: testrand.Bytes(32),
				NewEncryptedMetadataNonce:        testrand.Nonce(),
				Retention:                        testCase.retention,
			})
			require.NoError(t, err)

			return newObjStream
		})
	})
}

func TestGetSegmentPositionsAndKeys(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		t.Run("no segments", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			adapter := db.ChooseAdapter(testrand.UUID())
			result, err := adapter.GetSegmentPositionsAndKeys(ctx, testrand.UUID())
			require.NoError(t, err)
			require.Empty(t, result)
		})

		t.Run("multiple segments", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			obj := metabasetest.RandObjectStream()
			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			// Commit segments at sparse positions in an order that isn't sorted, so
			// we can verify the result is sorted by position.
			expected := []metabase.EncryptedKeyAndNonce{
				{Position: metabase.SegmentPosition{Part: 0, Index: 0}, EncryptedKeyNonce: testrand.Nonce().Bytes(), EncryptedKey: testrand.Bytes(32)},
				{Position: metabase.SegmentPosition{Part: 0, Index: 2}, EncryptedKeyNonce: testrand.Nonce().Bytes(), EncryptedKey: testrand.Bytes(32)},
				{Position: metabase.SegmentPosition{Part: 1, Index: 0}, EncryptedKeyNonce: testrand.Nonce().Bytes(), EncryptedKey: testrand.Bytes(32)},
			}
			commitOrder := []int{1, 2, 0}
			for _, i := range commitOrder {
				seg := expected[i]
				metabasetest.BeginSegment{
					Opts: metabase.BeginSegment{
						ObjectStream:        obj,
						Position:            seg.Position,
						RootPieceID:         storj.PieceID{byte(i + 1)},
						Pieces:              []metabase.Piece{{Number: 1, StorageNode: testrand.NodeID()}},
						ObjectExistsChecked: true,
					},
				}.Check(ctx, t, db)
				metabasetest.CommitSegment{
					Opts: metabase.CommitSegment{
						ObjectStream:      obj,
						Position:          seg.Position,
						RootPieceID:       storj.PieceID{1},
						Pieces:            metabase.Pieces{{Number: 0, StorageNode: storj.NodeID{2}}},
						EncryptedKey:      seg.EncryptedKey,
						EncryptedKeyNonce: seg.EncryptedKeyNonce,
						EncryptedETag:     []byte{5},
						EncryptedChecksum: []byte{6},
						EncryptedSize:     1024,
						PlainSize:         512,
						Redundancy:        metabasetest.DefaultRedundancy,
					},
				}.Check(ctx, t, db)
			}

			adapter := db.ChooseAdapter(obj.ProjectID)
			result, err := adapter.GetSegmentPositionsAndKeys(ctx, obj.StreamID)
			require.NoError(t, err)
			require.Equal(t, expected, result)

			// A stream with no segments returns nothing even after other streams have
			// segments committed.
			other, err := adapter.GetSegmentPositionsAndKeys(ctx, testrand.UUID())
			require.NoError(t, err)
			require.Empty(t, other)
		})
	})
}

func TestFinishMoveObjectConcurrentLock(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		if db.Implementation() != dbutil.Postgres {
			t.Skip("uses pg_blocking_pids to wait for the move")
		}
		future := time.Now().Add(time.Hour)
		for _, tc := range []struct {
			name  string
			mode  int
			until *time.Time
		}{
			{name: "legal hold", mode: 4},
			{name: "compliance", mode: 1, until: &future},
		} {
			t.Run(tc.name, func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)
				obj := metabasetest.CreateObjectVersioned(ctx, t, db, metabasetest.RandObjectStream(), 0)
				raw := db.ChooseAdapter(obj.ProjectID).(interface{ UnderlyingDB() tagsql.DB }).UnderlyingDB()
				tx, err := raw.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()

				// Leave protection uncommitted until the move has taken its statement snapshot.
				var pid int
				require.NoError(t, tx.QueryRowContext(ctx, `
					UPDATE objects SET retention_mode = $2, retain_until = $3
					WHERE stream_id = $1 RETURNING pg_backend_pid()`, obj.StreamID, tc.mode, tc.until).Scan(&pid))
				done := make(chan error, 1)
				go func() {
					done <- db.FinishMoveObject(ctx, metabase.FinishMoveObject{
						ObjectStream: obj.ObjectStream, NewBucket: "newbucket", NewEncryptedObjectKey: "newkey", NewVersioned: true,
					})
				}()
				require.Eventually(t, func() bool {
					var blocked bool
					err := raw.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1::INT4 = ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
					return err == nil && blocked
				}, 5*time.Second, 5*time.Millisecond)
				require.NoError(t, tx.Commit())
				require.True(t, metabase.ErrObjectLock.Has(<-done))

				objects, err := db.TestingAllObjects(ctx)
				require.NoError(t, err)
				require.Len(t, objects, 1)
				require.Equal(t, obj.ObjectStream, objects[0].ObjectStream)
				if tc.until == nil {
					require.True(t, objects[0].LegalHold)
				} else {
					require.Equal(t, storj.ComplianceMode, objects[0].Retention.Mode)
					require.WithinDuration(t, *tc.until, objects[0].Retention.RetainUntil, time.Microsecond)
				}
			})
		}
	})
}

func TestFinishMoveObjectSegmentPositions(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		obj := metabasetest.CreateObjectVersioned(ctx, t, db, metabasetest.RandObjectStream(), 2)
		before, err := db.TestingGetState(ctx)
		require.NoError(t, err)
		opts := metabase.FinishMoveObject{
			ObjectStream:          obj.ObjectStream,
			NewBucket:             "newbucket",
			NewEncryptedObjectKey: "newkey",
			NewVersioned:          true,
			NewSegmentKeys: []metabase.EncryptedKeyAndNonce{
				metabasetest.RandEncryptedKeyAndNonce(0),
				metabasetest.RandEncryptedKeyAndNonce(0),
			},
		}
		require.True(t, metabase.ErrInvalidRequest.Has(db.FinishMoveObject(ctx, opts)))
		after, err := db.TestingGetState(ctx)
		require.NoError(t, err)
		require.Equal(t, before, after)

		// Moving a key without changing the wrapped key still matches the segment.
		for i, seg := range before.Segments {
			opts.NewSegmentKeys[i] = metabase.EncryptedKeyAndNonce{
				Position:          seg.Position,
				EncryptedKeyNonce: seg.EncryptedKeyNonce,
				EncryptedKey:      seg.EncryptedKey,
			}
		}
		require.NoError(t, db.FinishMoveObject(ctx, opts))
	})
}

func TestFinishMoveObjectSegmentKeyBatches(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		// Put one key in the second TiDB batch.
		const count = 5001
		obj := metabasetest.RandObjectStream()
		metabasetest.CreatePendingObject(ctx, t, db, obj, 0)
		segments := make([]metabase.RawSegment, count)
		keys := make([]metabase.EncryptedKeyAndNonce, count)
		for i := range segments {
			pos := metabase.SegmentPosition{Index: uint32(i)}
			segments[i] = metabasetest.DefaultRawSegment(obj, pos)
			segments[i].PlainOffset = int64(i) * int64(segments[i].PlainSize)
			keys[i] = metabasetest.RandEncryptedKeyAndNonce(i)
		}
		require.NoError(t, db.TestingBatchInsertSegments(ctx, segments))
		source, err := db.CommitObject(ctx, metabase.CommitObject{ObjectStream: obj, Versioned: true})
		require.NoError(t, err)
		move := metabase.FinishMoveObject{
			ObjectStream:          source.ObjectStream,
			NewBucket:             "newbucket",
			NewEncryptedObjectKey: "newkey",
			NewVersioned:          true,
			NewSegmentKeys:        keys,
		}

		// A position from the first batch cannot appear again in the second.
		keys[count-1].Position = keys[0].Position
		require.True(t, metabase.ErrInvalidRequest.Has(db.FinishMoveObject(ctx, move)))

		// A missing position in the final batch must roll back earlier key updates.
		keys[count-1].Position.Index = count
		require.ErrorContains(t, db.FinishMoveObject(ctx, move), "segment is missing")
		before, err := db.BeginMoveObject(ctx, metabase.BeginMoveObject{ObjectLocation: obj.Location(), SegmentLimit: count})
		require.NoError(t, err)
		require.Len(t, before.EncryptedKeysNonces, count)
		for i, key := range before.EncryptedKeysNonces {
			require.Equal(t, segments[i].Position, key.Position)
			require.Equal(t, segments[i].EncryptedKey, key.EncryptedKey)
			require.Equal(t, segments[i].EncryptedKeyNonce, key.EncryptedKeyNonce)
		}

		// Include an unchanged key and send the rest out of order.
		keys[count-1].Position.Index = count - 1
		keys[1] = before.EncryptedKeysNonces[1]
		keys[0], keys[count-1] = keys[count-1], keys[0]
		require.NoError(t, db.FinishMoveObject(ctx, move))
		after, err := db.BeginMoveObject(ctx, metabase.BeginMoveObject{ObjectLocation: move.NewLocation(), SegmentLimit: count})
		require.NoError(t, err)
		require.Equal(t, source.StreamID, after.StreamID)
		keys[0], keys[count-1] = keys[count-1], keys[0]
		require.Len(t, after.EncryptedKeysNonces, count)
		for i, key := range after.EncryptedKeysNonces {
			require.Equal(t, keys[i], key, "segment %d", i)
		}
	})
}
