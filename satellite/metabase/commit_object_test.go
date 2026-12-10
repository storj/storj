// Copyright (C) 2020 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase_test

import (
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/errs"

	"storj.io/common/cfgstruct"
	"storj.io/common/memory"
	"storj.io/common/storj"
	"storj.io/common/testcontext"
	"storj.io/common/testrand"
	"storj.io/common/uuid"
	"storj.io/storj/satellite/metabase"
	"storj.io/storj/satellite/metabase/metabasetest"
	"storj.io/storj/satellite/metainfo"
	"storj.io/storj/shared/dbutil/txutil"
	"storj.io/storj/shared/tagsql"
)

func TestCommitObject_TimestampVersioning(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		t.Run("commit without version change", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			// When committing an there is no newer version, we should keep the same version
			// to avoid changing the primary key unnecessarily.
			objectStream := metabasetest.RandObjectStream()
			objectStream.Version = metabase.NextVersion
			object1 := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream: objectStream,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)
			require.Greater(t, object1.Version, int64(0))

			committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: object1.ObjectStream,
				},
				ExpectVersion: object1.Version,
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: metabasetest.ObjectsToRaw(committed),
			}.Check(ctx, t, db)
		})

		t.Run("commit with version change", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			// When committing an there are newer version, we should create a new version
			// to ensure correct ordering.
			objectStream := metabasetest.RandObjectStream()
			objectStream.Version = metabase.NextVersion

			object1 := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream: objectStream,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)
			assert.Greater(t, object1.Version, int64(0))

			objectStream2 := objectStream
			objectStream2.StreamID = testrand.UUID()
			object2 := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream: objectStream2,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)
			assert.Greater(t, object2.Version, object1.Version)

			committed1 := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: object1.ObjectStream,
				},
			}.Check(ctx, t, db)
			assert.Greater(t, committed1.Version, object2.Version)

			metabasetest.Verify{
				Objects: metabasetest.ObjectsToRaw(committed1, object2),
			}.Check(ctx, t, db)
		})
		t.Run("commit inline object", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			// When committing an there are newer version, we should create a new version
			// to ensure correct ordering.
			objectStream := metabasetest.RandObjectStream()
			objectStream.Version = metabase.NextVersion

			object1 := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream: objectStream,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)
			assert.Greater(t, object1.Version, int64(0))

			encryptedKey := testrand.Bytes(32)
			encryptedKeyNonce := testrand.Bytes(24)
			inlineData := []byte{1, 2, 3, 4}

			objectStream2 := objectStream
			objectStream2.StreamID = testrand.UUID()
			object2 := metabasetest.CommitInlineObject{Opts: metabase.CommitInlineObject{
				ObjectStream: objectStream2,
				Encryption:   metabasetest.DefaultEncryption,
				CommitInlineSegment: metabase.CommitInlineSegment{
					ObjectStream:      objectStream2,
					EncryptedKey:      encryptedKey,
					EncryptedKeyNonce: encryptedKeyNonce,
					PlainSize:         4,
					InlineData:        inlineData,
				},
			}}.Check(ctx, t, db)
			assert.Greater(t, object2.Version, object1.Version)

			metabasetest.Verify{
				Objects: metabasetest.ObjectsToRaw(object1, object2),
				Segments: []metabase.RawSegment{
					{
						StreamID:          object2.StreamID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce,
						CreatedAt:         object2.CreatedAt,
						PlainSize:         4,
						EncryptedSize:     int32(len(inlineData)),
						InlineData:        inlineData,
					},
				},
			}.Check(ctx, t, db)
		})
	}, metabasetest.WithTimestampVersioning)
}

func TestCommitObject(t *testing.T) {
	metabasetest.RunWithConfig(t, metabase.Config{
		ApplicationName:  "metabase-tests",
		MaxNumberOfParts: 10000,
	}, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		obj := metabasetest.RandObjectStream()

		for _, test := range metabasetest.InvalidObjectStreams(obj) {
			test := test
			t.Run(test.Name, func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)
				metabasetest.CommitObject{
					Opts: metabase.CommitObject{
						ObjectStream: test.ObjectStream,
					},
					ErrClass: test.ErrClass,
					ErrText:  test.ErrText,
				}.Check(ctx, t, db)
				metabasetest.Verify{}.Check(ctx, t, db)
			})
		}

		t.Run("invalid EncryptedMetadata", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			for i, scenario := range metabasetest.InvalidEncryptedUserDataScenarios() {
				t.Log(i)

				stream := obj
				stream.ObjectKey = metabase.ObjectKey(fmt.Sprint(i))
				opts := metabase.CommitObject{
					ObjectStream: stream,
					Encryption:   metabasetest.DefaultEncryption,

					SetEncryptedMetadata: true,
					EncryptedUserData:    scenario.EncryptedUserData,
				}

				metabasetest.CommitObject{
					Opts:     opts,
					ErrClass: &metabase.ErrInvalidRequest,
					ErrText:  scenario.ErrText,
				}.Check(ctx, t, db)
			}

			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("version without pending", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: metabase.ObjectStream{
						ProjectID:  obj.ProjectID,
						BucketName: obj.BucketName,
						ObjectKey:  obj.ObjectKey,
						Version:    5,
						StreamID:   obj.StreamID,
					},
				},
				ErrClass: &metabase.ErrObjectNotFound,
				ErrText:  "metabase: object with specified version and pending status is missing", // TODO: this error message could be better
			}.Check(ctx, t, db)
			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("version", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: metabase.ObjectStream{
						ProjectID:  obj.ProjectID,
						BucketName: obj.BucketName,
						ObjectKey:  obj.ObjectKey,
						Version:    5,
						StreamID:   obj.StreamID,
					},
					Encryption: metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			userData := metabasetest.RandEncryptedUserDataWithoutETag()

			object := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: metabase.ObjectStream{
						ProjectID:  obj.ProjectID,
						BucketName: obj.BucketName,
						ObjectKey:  obj.ObjectKey,
						Version:    5,
						StreamID:   obj.StreamID,
					},
					SetEncryptedMetadata: true,
					EncryptedUserData:    userData,
				},
			}.Check(ctx, t, db)

			// disallow for double commit
			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: metabase.ObjectStream{
						ProjectID:  obj.ProjectID,
						BucketName: obj.BucketName,
						ObjectKey:  obj.ObjectKey,
						Version:    5,
						StreamID:   obj.StreamID,
					},
				},
				ErrClass: &metabase.ErrObjectNotFound,
				ErrText:  "metabase: object with specified version and pending status is missing", // TODO: this error message could be better
			}.Check(ctx, t, db)

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(object)}.Check(ctx, t, db)
		})

		t.Run("disallow delete but nothing to delete", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: metabase.ObjectStream{
						ProjectID:  obj.ProjectID,
						BucketName: obj.BucketName,
						ObjectKey:  obj.ObjectKey,
						Version:    5,
						StreamID:   obj.StreamID,
					},
					Encryption: metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			userData := metabasetest.RandEncryptedUserDataWithoutETag()

			object := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: metabase.ObjectStream{
						ProjectID:  obj.ProjectID,
						BucketName: obj.BucketName,
						ObjectKey:  obj.ObjectKey,
						Version:    5,
						StreamID:   obj.StreamID,
					},
					SetEncryptedMetadata: true,
					EncryptedUserData:    userData,
					DisallowDelete:       true,
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(object)}.Check(ctx, t, db)
		})

		t.Run("disallow delete when committing unversioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			unversionedStream := obj
			unversionedStream.Version = 3
			unversionedObject := metabasetest.CreateObject(ctx, t, db, unversionedStream, 0)

			object := metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: metabase.ObjectStream{
						ProjectID:  obj.ProjectID,
						BucketName: obj.BucketName,
						ObjectKey:  obj.ObjectKey,
						Version:    5,
						StreamID:   obj.StreamID,
					},
					Encryption: metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			userData := metabasetest.RandEncryptedUserDataWithoutETag()

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: metabase.ObjectStream{
						ProjectID:  obj.ProjectID,
						BucketName: obj.BucketName,
						ObjectKey:  obj.ObjectKey,
						Version:    5,
						StreamID:   obj.StreamID,
					},
					EncryptedUserData: userData,
					DisallowDelete:    true,
				},
				ErrClass: &metabase.ErrPermissionDenied,
				ErrText:  "no permissions to delete existing object",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(unversionedObject),
					metabasetest.ObjectsToRaw(object)[0],
				},
			}.Check(ctx, t, db)
		})

		t.Run("assign plain_offset", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			rootPieceID := testrand.PieceID()
			pieces := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey := testrand.Bytes(32)
			encryptedKeyNonce := testrand.Bytes(32)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,
					Position:     metabase.SegmentPosition{Index: 0},
					RootPieceID:  rootPieceID,
					Pieces:       pieces,

					EncryptedKey:      encryptedKey,
					EncryptedKeyNonce: encryptedKeyNonce,

					EncryptedSize: 1024,
					PlainSize:     512,
					PlainOffset:   999999,

					Redundancy: metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,
					Position:     metabase.SegmentPosition{Index: 1},
					RootPieceID:  rootPieceID,
					Pieces:       pieces,

					EncryptedKey:      encryptedKey,
					EncryptedKeyNonce: encryptedKeyNonce,

					EncryptedSize: 1024,
					PlainSize:     512,
					PlainOffset:   999999,

					Redundancy: metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			object := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Segments: []metabase.RawSegment{
					{
						StreamID:  obj.StreamID,
						Position:  metabase.SegmentPosition{Index: 0},
						CreatedAt: object.CreatedAt,

						RootPieceID:       rootPieceID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce,

						EncryptedSize: 1024,
						PlainSize:     512,
						PlainOffset:   0,

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces,
					},
					{
						StreamID:  obj.StreamID,
						Position:  metabase.SegmentPosition{Index: 1},
						CreatedAt: object.CreatedAt,

						RootPieceID:       rootPieceID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce,

						EncryptedSize: 1024,
						PlainSize:     512,
						PlainOffset:   512,

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces,
					},
				},
				Objects: metabasetest.ObjectsToRaw(object),
			}.Check(ctx, t, db)
		})

		t.Run("large object over 2 GB", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			rootPieceID := testrand.PieceID()
			pieces := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey := testrand.Bytes(32)
			encryptedKeyNonce := testrand.Bytes(32)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,
					Position:     metabase.SegmentPosition{Index: 0},
					RootPieceID:  rootPieceID,
					Pieces:       pieces,

					EncryptedKey:      encryptedKey,
					EncryptedKeyNonce: encryptedKeyNonce,

					EncryptedSize: math.MaxInt32,
					PlainSize:     math.MaxInt32,
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,
					Position:     metabase.SegmentPosition{Index: 1},
					RootPieceID:  rootPieceID,
					Pieces:       pieces,

					EncryptedKey:      encryptedKey,
					EncryptedKeyNonce: encryptedKeyNonce,

					EncryptedSize: math.MaxInt32,
					PlainSize:     math.MaxInt32,
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			object := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Segments: []metabase.RawSegment{
					{
						StreamID:  obj.StreamID,
						Position:  metabase.SegmentPosition{Index: 0},
						CreatedAt: object.CreatedAt,

						RootPieceID:       rootPieceID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce,

						EncryptedSize: math.MaxInt32,
						PlainSize:     math.MaxInt32,

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces,
					},
					{
						StreamID:  obj.StreamID,
						Position:  metabase.SegmentPosition{Index: 1},
						CreatedAt: object.CreatedAt,

						RootPieceID:       rootPieceID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce,

						EncryptedSize: math.MaxInt32,
						PlainSize:     math.MaxInt32,
						PlainOffset:   math.MaxInt32,

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces,
					},
				},
				Objects: metabasetest.ObjectsToRaw(object),
			}.Check(ctx, t, db)
		})

		t.Run("commit with encryption", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
					Encryption:   storj.EncryptionParameters{},
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "Encryption is missing",
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
					Encryption: storj.EncryptionParameters{
						CipherSuite: storj.EncAESGCM,
					},
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "Encryption.BlockSize is negative or zero",
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
					Encryption: storj.EncryptionParameters{
						CipherSuite: storj.EncAESGCM,
						BlockSize:   -1,
					},
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "Encryption.BlockSize is negative or zero",
			}.Check(ctx, t, db)

			object := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
					Encryption: storj.EncryptionParameters{
						CipherSuite: storj.EncAESGCM,
						BlockSize:   512,
					},
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(object)}.Check(ctx, t, db)
		})

		t.Run("commit with encryption (no override)", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			object := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
					// set different encryption than with BeginObjectExactVersion
					Encryption: storj.EncryptionParameters{
						CipherSuite: storj.EncNull,
						BlockSize:   512,
					},
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(object)}.Check(ctx, t, db)
		})

		t.Run("commit with metadata (no overwrite)", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			userData := metabasetest.RandEncryptedUserDataWithChecksum()

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream:      obj,
					Encryption:        metabasetest.DefaultEncryption,
					EncryptedUserData: userData,
				},
			}.Check(ctx, t, db)

			object := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(object)}.Check(ctx, t, db)
		})

		t.Run("commit with metadata (overwrite)", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			userData := metabasetest.RandEncryptedUserDataWithChecksum()

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream:      obj,
					Encryption:        metabasetest.DefaultEncryption,
					EncryptedUserData: userData,
				},
			}.Check(ctx, t, db)

			object := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,

					SetEncryptedMetadata: true,
					EncryptedUserData:    userData,
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(object)}.Check(ctx, t, db)
		})

		t.Run("commit with empty metadata (overwrite)", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream:      obj,
					Encryption:        metabasetest.DefaultEncryption,
					EncryptedUserData: metabasetest.RandEncryptedUserDataWithChecksum(),
				},
			}.Check(ctx, t, db)

			object := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,

					SetEncryptedMetadata: true,
					EncryptedUserData:    metabase.EncryptedUserData{},
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(object)}.Check(ctx, t, db)
		})

		t.Run("require checksum if pending has checksum algorithm", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			userData := metabasetest.RandEncryptedUserDataWithChecksum()
			userData.Checksum.EncryptedValue = nil

			pending := metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream:      obj,
					Encryption:        metabasetest.DefaultEncryption,
					EncryptedUserData: userData,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream:         obj,
					SetEncryptedMetadata: false,
				},
				ErrClass: &metabase.ErrChecksumMissing,
				ErrText:  "An encrypted checksum must be provided if the pending object's checksum algorithm is set",
			}.Check(ctx, t, db)

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(pending)}.Check(ctx, t, db)
		})

		t.Run("commit with retention configuration", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			now := time.Now()

			retention := metabase.Retention{
				Mode:        storj.ComplianceMode,
				RetainUntil: now.Add(time.Minute),
			}

			objA := metabasetest.RandObjectStream()
			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: objA,
					Encryption:   metabasetest.DefaultEncryption,
					Retention:    retention,
				},
			}.Check(ctx, t, db)

			objectA := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: objA,
				},
			}.Check(ctx, t, db)

			metabasetest.EqualRetention(t, retention, objectA.Retention)

			// use negative version to go through different code path
			objB := metabasetest.RandObjectStream()
			objB.Version = -1
			objectB := metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: objB,
					Encryption:   metabasetest.DefaultEncryption,
					Retention:    retention,
				},
			}.Check(ctx, t, db)

			objectB = metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: objectB.ObjectStream,
				},
			}.Check(ctx, t, db)

			metabasetest.EqualRetention(t, retention, objectA.Retention)

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(objectA, objectB)}.Check(ctx, t, db)
		})

		t.Run("commit with retention configuration and expiration", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			future := time.Now().Add(time.Minute)

			object := metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
					Retention: metabase.Retention{
						Mode:        storj.ComplianceMode,
						RetainUntil: future,
					},
					TestingBypassVerify: true,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
					ExpiresAt:    &future,
				},
				ErrClass: &metabase.Error,
				ErrText:  "object expiration must not be set if Object Lock configuration is set",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{metabase.RawObject(object)},
			}.Check(ctx, t, db)
		})
	})
}

func TestCommitObjectVersioned(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		obj := metabasetest.RandObjectStream()
		obj.Version = metabase.NextVersion

		t.Run("Commit versioned only", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			zombieExpiration := time.Now().Add(24 * time.Hour)

			v1 := obj
			v1Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v1,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 1,
			}.Check(ctx, t, db)
			v1.Version = 1

			v2 := obj
			v2Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v2,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 2,
			}.Check(ctx, t, db)
			v2.Version = 2

			v3 := obj
			v3Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v3,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 3,
			}.Check(ctx, t, db)
			v3.Version = 3

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Object, v2Object, v3Object)}.Check(ctx, t, db)

			v1Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v1,
					Versioned:    true,
				},
				ExpectVersion: v3.Version + 1,
			}.Check(ctx, t, db)
			v1.Version = v3.Version + 1

			v2Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v2,
					Versioned:    true,
				},
				ExpectVersion: v3.Version + 2,
			}.Check(ctx, t, db)
			v2.Version = v1.Version + 1

			v3Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v3,
					Versioned:    true,
				},
				ExpectVersion: v3.Version + 3,
			}.Check(ctx, t, db)
			v3.Version = v2.Version + 1

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Committed, v2Committed, v3Committed)}.Check(ctx, t, db)
		})

		t.Run("Commit unversioned then versioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			zombieExpiration := time.Now().Add(24 * time.Hour)

			v1 := obj
			v1Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v1,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 1,
			}.Check(ctx, t, db)
			v1.Version = 1

			v2 := obj
			v2Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v2,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 2,
			}.Check(ctx, t, db)
			v2.Version = 2

			v3 := obj
			v3Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v3,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 3,
			}.Check(ctx, t, db)
			v3.Version = 3

			v4 := obj
			v4Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v4,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 4,
			}.Check(ctx, t, db)
			v4.Version = 4

			// allow having multiple pending objects

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Object, v2Object, v3Object, v4Object)}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v3,
				},
				ExpectVersion: 5,
			}.Check(ctx, t, db)
			v3.Version = 5

			v1Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v1,
				},
				ExpectVersion: 5,
			}.Check(ctx, t, db)
			v1.Version = 5

			// The latter commit should overwrite the v3.
			// When pending objects table is enabled, then objects
			// get the version during commit, hence the latest version
			// will be the max.

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Committed, v2Object, v4Object)}.Check(ctx, t, db)

			v2Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v2,
					Versioned:    true,
				},
				ExpectVersion: 6,
			}.Check(ctx, t, db)
			v2.Version = 6

			v4Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v4,
					Versioned:    true,
				},
				ExpectVersion: 7,
			}.Check(ctx, t, db)
			v4.Version = 7

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Committed, v2Committed, v4Committed)}.Check(ctx, t, db)
		})

		t.Run("Commit versioned then unversioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			zombieExpiration := time.Now().Add(24 * time.Hour)

			v1 := obj
			v1Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v1,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 1,
			}.Check(ctx, t, db)
			v1.Version = 1

			v2 := obj
			v2Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v2,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 2,
			}.Check(ctx, t, db)
			v2.Version = 2

			v3 := obj
			v3Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v3,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 3,
			}.Check(ctx, t, db)
			v3.Version = 3

			v4 := obj
			v4Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v4,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 4,
			}.Check(ctx, t, db)
			v4.Version = 4

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Object, v2Object, v3Object, v4Object)}.Check(ctx, t, db)

			v1Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v1,
					Versioned:    true,
				},
				ExpectVersion: 5,
			}.Check(ctx, t, db)
			v1.Version = 5

			v3Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v3,
					Versioned:    true,
				},
				ExpectVersion: 6,
			}.Check(ctx, t, db)
			v3.Version = 6

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Committed, v2Object, v3Committed, v4Object)}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v2,
				},
				ExpectVersion: 7,
			}.Check(ctx, t, db)
			v2.Version = 7

			v4Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v4,
				},
				ExpectVersion: 7,
			}.Check(ctx, t, db)
			v4.Version = 7

			// committing v4 should overwrite the previous unversioned commit (v2),
			// so v2 is not in the result check
			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Committed, v3Committed, v4Committed)}.Check(ctx, t, db)
		})

		t.Run("Commit mixed versioned and unversioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			zombieExpiration := time.Now().Add(24 * time.Hour)

			v1 := obj
			v1Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v1,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 1,
			}.Check(ctx, t, db)
			v1.Version = 1

			v2 := obj
			v2Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v2,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 2,
			}.Check(ctx, t, db)
			v2.Version = 2

			v3 := obj
			v3Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v3,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 3,
			}.Check(ctx, t, db)
			v3.Version = 3

			v4 := obj
			v4Object := metabasetest.BeginObjectNextVersion{
				Opts: metabase.BeginObjectNextVersion{
					ObjectStream:           v4,
					Encryption:             metabasetest.DefaultEncryption,
					ZombieDeletionDeadline: &zombieExpiration,
				},
				Version: 4,
			}.Check(ctx, t, db)
			v4.Version = 4

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Object, v2Object, v3Object, v4Object)}.Check(ctx, t, db)

			v1Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v1,
					Versioned:    true,
				},
				ExpectVersion: 5,
			}.Check(ctx, t, db)
			v1.Version = 5

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Committed, v2Object, v3Object, v4Object)}.Check(ctx, t, db)

			v2Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v2,
				},
				ExpectVersion: 6,
			}.Check(ctx, t, db)
			v2.Version = 6

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Committed, v2Committed, v3Object, v4Object)}.Check(ctx, t, db)

			v3Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v3,
					Versioned:    true,
				},
				ExpectVersion: 7,
			}.Check(ctx, t, db)
			v3.Version = 7

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Committed, v2Committed, v3Committed, v4Object)}.Check(ctx, t, db)

			v4Committed := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: v4,
				},
				ExpectVersion: 8,
			}.Check(ctx, t, db)
			v4.Version = 8

			// committing v4 should overwrite the previous unversioned commit (v2),
			// so v2 is not in the result check
			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(v1Committed, v3Committed, v4Committed)}.Check(ctx, t, db)
		})

		t.Run("Commit large number mixed versioned and unversioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			// half the commits are versioned half are unversioned
			numCommits := 1000

			objs := make([]*metabase.ObjectStream, numCommits)
			for i := 0; i < numCommits; i++ {
				v := obj
				objs[i] = &v

				zombieExpiration := time.Now().Add(24 * time.Hour)
				metabasetest.BeginObjectNextVersion{
					Opts: metabase.BeginObjectNextVersion{
						ObjectStream:           v,
						Encryption:             metabasetest.DefaultEncryption,
						ZombieDeletionDeadline: &zombieExpiration,
					},
					Version: metabase.Version(i + 1),
				}.Check(ctx, t, db)
				v.Version = metabase.Version(i + 1)
			}

			var unversionedObject metabase.Object
			rawObjects := make([]metabase.RawObject, 0, len(objs))
			for i := range objs {
				versioned := i%2 == 0

				object := metabasetest.CommitObject{
					Opts: metabase.CommitObject{
						ObjectStream: *objs[i],
						Versioned:    versioned,
					},
				}.Check(ctx, t, db)

				if versioned {
					rawObjects = append(rawObjects, metabase.RawObject(object))
				} else {
					unversionedObject = object
				}
			}

			// all the unversioned commits overwrite previous unversioned commits,
			// so the result should only contain a single/last unversioned commit.
			rawObjects = append(rawObjects, metabase.RawObject(unversionedObject))

			metabasetest.Verify{Objects: rawObjects}.Check(ctx, t, db)
		})

		t.Run("Commit pending objects with negative version", func(t *testing.T) {
			obj := metabasetest.RandObjectStream()

			expectedObjects := []metabase.RawObject{}
			for i := range 5 {
				obj.Version = metabase.Version(-1 * testrand.Int63n(math.MaxInt64))
				pendingObject := metabasetest.BeginObjectExactVersion{
					Opts: metabase.BeginObjectExactVersion{
						ObjectStream: obj,
						Encryption:   metabasetest.DefaultEncryption,
					},
				}.Check(ctx, t, db)

				object := metabasetest.CommitObject{
					Opts: metabase.CommitObject{
						ObjectStream: pendingObject.ObjectStream,
						Versioned:    true,
					},
					ExpectVersion: metabase.Version(i + 1),
				}.Check(ctx, t, db)

				expectedObjects = append(expectedObjects, metabase.RawObject(object))
			}
			metabasetest.Verify{
				Objects: expectedObjects,
			}.Check(ctx, t, db)
		})
	})
}

func TestCommitObjectWithIncorrectPartSize(t *testing.T) {
	metabasetest.RunWithConfig(t, metabase.Config{
		ApplicationName:  "satellite-test",
		MinPartSize:      5 * memory.MiB,
		MaxNumberOfParts: 1000,
	}, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		obj := metabasetest.RandObjectStream()

		t.Run("part size less then 5MB", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object := metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			rootPieceID := testrand.PieceID()
			pieces := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey := testrand.Bytes(32)
			encryptedKeyNonce := testrand.Nonce()

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,
					Position:     metabase.SegmentPosition{Part: 0, Index: 0},
					RootPieceID:  rootPieceID,
					Pieces:       pieces,

					EncryptedKey:      encryptedKey,
					EncryptedKeyNonce: encryptedKeyNonce[:],

					EncryptedSize: 2 * memory.MiB.Int32(),
					PlainSize:     2 * memory.MiB.Int32(),
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,
					Position:     metabase.SegmentPosition{Part: 1, Index: 0},
					RootPieceID:  rootPieceID,
					Pieces:       pieces,

					EncryptedKey:      encryptedKey,
					EncryptedKeyNonce: encryptedKeyNonce[:],

					EncryptedSize: 2 * memory.MiB.Int32(),
					PlainSize:     2 * memory.MiB.Int32(),
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
				},
				ErrClass: &metabase.ErrFailedPrecondition,
				ErrText:  "size of part number 0 is below minimum threshold, got: 2.0 MiB, min: 5.0 MiB",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: metabasetest.ObjectsToRaw(object),
				Segments: []metabase.RawSegment{
					{
						StreamID:  obj.StreamID,
						Position:  metabase.SegmentPosition{Part: 0, Index: 0},
						CreatedAt: object.CreatedAt,

						RootPieceID:       rootPieceID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce[:],

						EncryptedSize: 2 * memory.MiB.Int32(),
						PlainSize:     2 * memory.MiB.Int32(),

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces,
					},
					{
						StreamID:  obj.StreamID,
						Position:  metabase.SegmentPosition{Part: 1, Index: 0},
						CreatedAt: object.CreatedAt,

						RootPieceID:       rootPieceID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce[:],

						EncryptedSize: 2 * memory.MiB.Int32(),
						PlainSize:     2 * memory.MiB.Int32(),

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces,
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("size validation with part with multiple segments", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			rootPieceID := testrand.PieceID()
			pieces := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey := testrand.Bytes(32)
			encryptedKeyNonce := testrand.Nonce()

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,
					Position:     metabase.SegmentPosition{Part: 1, Index: 0},
					RootPieceID:  rootPieceID,
					Pieces:       pieces,

					EncryptedKey:      encryptedKey,
					EncryptedKeyNonce: encryptedKeyNonce[:],

					EncryptedSize: memory.MiB.Int32(),
					PlainSize:     memory.MiB.Int32(),
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,
					Position:     metabase.SegmentPosition{Part: 1, Index: 1},
					RootPieceID:  rootPieceID,
					Pieces:       pieces,

					EncryptedKey:      encryptedKey,
					EncryptedKeyNonce: encryptedKeyNonce[:],

					EncryptedSize: memory.MiB.Int32(),
					PlainSize:     memory.MiB.Int32(),
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			object := metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: metabasetest.ObjectsToRaw(object),
				Segments: []metabase.RawSegment{
					{
						StreamID:  obj.StreamID,
						Position:  metabase.SegmentPosition{Part: 1, Index: 0},
						CreatedAt: object.CreatedAt,

						RootPieceID:       rootPieceID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce[:],

						EncryptedSize: memory.MiB.Int32(),
						PlainSize:     memory.MiB.Int32(),

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces,
					},
					{
						StreamID:  obj.StreamID,
						Position:  metabase.SegmentPosition{Part: 1, Index: 1},
						CreatedAt: object.CreatedAt,

						RootPieceID:       rootPieceID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce[:],

						EncryptedSize: memory.MiB.Int32(),
						PlainSize:     memory.MiB.Int32(),
						PlainOffset:   memory.MiB.Int64(),

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces,
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("size validation with multiple parts", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object := metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			rootPieceID := testrand.PieceID()
			pieces := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey := testrand.Bytes(32)
			encryptedKeyNonce := testrand.Nonce()
			partsSizes := []memory.Size{6 * memory.MiB, 1 * memory.MiB, 1 * memory.MiB}

			for i, size := range partsSizes {
				metabasetest.CommitSegment{
					Opts: metabase.CommitSegment{
						ObjectStream: obj,
						Position:     metabase.SegmentPosition{Part: uint32(i + 1), Index: 1},
						RootPieceID:  rootPieceID,
						Pieces:       pieces,

						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce[:],

						EncryptedSize: size.Int32(),
						PlainSize:     size.Int32(),
						Redundancy:    metabasetest.DefaultRedundancy,
					},
				}.Check(ctx, t, db)
			}

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
				},
				ErrClass: &metabase.ErrFailedPrecondition,
				ErrText:  "size of part number 2 is below minimum threshold, got: 1.0 MiB, min: 5.0 MiB",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: metabasetest.ObjectsToRaw(object),
				Segments: []metabase.RawSegment{
					{
						StreamID:  obj.StreamID,
						Position:  metabase.SegmentPosition{Part: 1, Index: 1},
						CreatedAt: object.CreatedAt,

						RootPieceID:       rootPieceID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce[:],

						EncryptedSize: 6 * memory.MiB.Int32(),
						PlainSize:     6 * memory.MiB.Int32(),

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces,
					},
					{
						StreamID:  obj.StreamID,
						Position:  metabase.SegmentPosition{Part: 2, Index: 1},
						CreatedAt: object.CreatedAt,

						RootPieceID:       rootPieceID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce[:],

						EncryptedSize: memory.MiB.Int32(),
						PlainSize:     memory.MiB.Int32(),

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces,
					},
					{
						StreamID:  obj.StreamID,
						Position:  metabase.SegmentPosition{Part: 3, Index: 1},
						CreatedAt: object.CreatedAt,

						RootPieceID:       rootPieceID,
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce[:],

						EncryptedSize: memory.MiB.Int32(),
						PlainSize:     memory.MiB.Int32(),

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces,
					},
				},
			}.Check(ctx, t, db)
		})
	})
}

func TestCommitObjectWithIncorrectAmountOfParts(t *testing.T) {
	metabasetest.RunWithConfig(t, metabase.Config{
		ApplicationName:  "satellite-test",
		MinPartSize:      5 * memory.MiB,
		MaxNumberOfParts: 3,
	}, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		obj := metabasetest.RandObjectStream()

		t.Run("number of parts check", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object := metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)
			now := object.CreatedAt

			rootPieceID := testrand.PieceID()
			pieces := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey := testrand.Bytes(32)
			encryptedKeyNonce := testrand.Nonce()

			var segments []metabase.RawSegment

			for i := 1; i < 5; i++ {
				metabasetest.CommitSegment{
					Opts: metabase.CommitSegment{
						ObjectStream: obj,
						Position:     metabase.SegmentPosition{Part: uint32(i), Index: 0},
						RootPieceID:  rootPieceID,
						Pieces:       pieces,

						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce[:],

						EncryptedSize: 6 * memory.MiB.Int32(),
						PlainSize:     6 * memory.MiB.Int32(),
						Redundancy:    metabasetest.DefaultRedundancy,
					},
				}.Check(ctx, t, db)

				segments = append(segments, metabase.RawSegment{
					StreamID:  obj.StreamID,
					Position:  metabase.SegmentPosition{Part: uint32(i), Index: 0},
					CreatedAt: now,

					RootPieceID:       rootPieceID,
					EncryptedKey:      encryptedKey,
					EncryptedKeyNonce: encryptedKeyNonce[:],

					EncryptedSize: 6 * memory.MiB.Int32(),
					PlainSize:     6 * memory.MiB.Int32(),

					Redundancy: metabasetest.DefaultRedundancy,

					Pieces: pieces,
				})
			}

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
				},
				ErrClass: &metabase.ErrFailedPrecondition,
				ErrText:  "exceeded maximum number of parts: 3",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects:  metabasetest.ObjectsToRaw(object),
				Segments: segments,
			}.Check(ctx, t, db)
		})
	})
}

func TestCommitObjectWithSegments(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		obj := metabasetest.RandObjectStream()

		t.Run("invalid order", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			pos00 := metabase.SegmentPosition{Part: 0, Index: 0}
			pos01 := metabase.SegmentPosition{Part: 0, Index: 1}
			pos10 := metabase.SegmentPosition{Part: 1, Index: 0}

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream:     obj,
					SpecificSegments: true,
					OnlySegments: []metabase.SegmentPosition{
						pos01,
						pos00,
					},
				},
				ErrClass: &metabase.Error,
				ErrText:  "segments not in ascending order, got {0 1} before {0 0}",
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream:     obj,
					SpecificSegments: true,
					OnlySegments: []metabase.SegmentPosition{
						pos10,
						pos00,
					},
				},
				ErrClass: &metabase.Error,
				ErrText:  "segments not in ascending order, got {1 0} before {0 0}",
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream:     obj,
					SpecificSegments: true,
					OnlySegments: []metabase.SegmentPosition{
						pos00,
						pos00,
					},
				},
				ErrClass: &metabase.Error,
				ErrText:  "segments not in ascending order, got {0 0} before {0 0}",
			}.Check(ctx, t, db)

			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("segments missing in database", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object := metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)

			pos00 := metabase.SegmentPosition{Part: 0, Index: 0}
			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream:     obj,
					SpecificSegments: true,
					OnlySegments: []metabase.SegmentPosition{
						pos00,
					},
				},
				ErrClass: &metabase.Error,
				ErrText:  "segments and database does not match: {0 0}: segment not committed",
			}.Check(ctx, t, db)

			metabasetest.Verify{Objects: metabasetest.ObjectsToRaw(object)}.Check(ctx, t, db)
		})

		t.Run("delete segments that are not in proofs", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)
			now := time.Now()

			pos00 := metabase.SegmentPosition{Part: 0, Index: 0}
			rootPieceID00 := testrand.PieceID()
			pieces00 := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey00 := testrand.Bytes(32)
			encryptedKeyNonce00 := testrand.Bytes(32)

			pos01 := metabase.SegmentPosition{Part: 0, Index: 1}
			rootPieceID01 := testrand.PieceID()
			pieces01 := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey01 := testrand.Bytes(32)
			encryptedKeyNonce01 := testrand.Bytes(32)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,

					Position:    pos00,
					RootPieceID: rootPieceID00,
					Pieces:      pieces00,

					EncryptedKey:      encryptedKey00,
					EncryptedKeyNonce: encryptedKeyNonce00,

					EncryptedSize: 1024,
					PlainSize:     512,
					PlainOffset:   0,
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,

					Position:    pos01,
					RootPieceID: rootPieceID01,
					Pieces:      pieces01,

					EncryptedKey:      encryptedKey01,
					EncryptedKeyNonce: encryptedKeyNonce01,

					EncryptedSize: 1024,
					PlainSize:     512,
					PlainOffset:   0,
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream:     obj,
					SpecificSegments: true,
					OnlySegments: []metabase.SegmentPosition{
						pos01,
					},
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					{
						ObjectStream: obj,
						CreatedAt:    now,
						Status:       metabase.CommittedUnversioned,
						SegmentCount: 1,

						TotalPlainSize:     512,
						TotalEncryptedSize: 1024,
						FixedSegmentSize:   -1,

						Encryption: metabasetest.DefaultEncryption,
					},
				},
				Segments: []metabase.RawSegment{
					{
						StreamID:  obj.StreamID,
						Position:  pos01,
						CreatedAt: now,

						RootPieceID:       rootPieceID01,
						EncryptedKey:      encryptedKey01,
						EncryptedKeyNonce: encryptedKeyNonce01,

						EncryptedSize: 1024,
						PlainOffset:   0,
						PlainSize:     512,

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces01,
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("delete inline segments that are not in proofs", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)
			now := time.Now()

			pos00 := metabase.SegmentPosition{Part: 0, Index: 0}
			data00 := testrand.Bytes(32)
			encryptedKey00 := testrand.Bytes(32)
			encryptedKeyNonce00 := testrand.Bytes(32)

			pos01 := metabase.SegmentPosition{Part: 0, Index: 1}
			data01 := testrand.Bytes(1024)
			encryptedKey01 := testrand.Bytes(32)
			encryptedKeyNonce01 := testrand.Bytes(32)

			metabasetest.CommitInlineSegment{
				Opts: metabase.CommitInlineSegment{
					ObjectStream: obj,
					Position:     pos00,

					EncryptedKey:      encryptedKey00,
					EncryptedKeyNonce: encryptedKeyNonce00,

					PlainSize:   512,
					PlainOffset: 0,

					InlineData: data00,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitInlineSegment{
				Opts: metabase.CommitInlineSegment{
					ObjectStream: obj,
					Position:     pos01,

					EncryptedKey:      encryptedKey01,
					EncryptedKeyNonce: encryptedKeyNonce01,

					PlainSize:   512,
					PlainOffset: 0,

					InlineData: data01,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream:     obj,
					SpecificSegments: true,
					OnlySegments: []metabase.SegmentPosition{
						pos01,
					},
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					{
						ObjectStream: obj,
						CreatedAt:    now,
						Status:       metabase.CommittedUnversioned,
						SegmentCount: 1,

						TotalPlainSize:     512,
						TotalEncryptedSize: 1024,
						FixedSegmentSize:   -1,

						Encryption: metabasetest.DefaultEncryption,
					},
				},
				Segments: []metabase.RawSegment{
					{
						StreamID:  obj.StreamID,
						Position:  pos01,
						CreatedAt: now,

						EncryptedKey:      encryptedKey01,
						EncryptedKeyNonce: encryptedKeyNonce01,

						EncryptedSize: 1024,
						PlainOffset:   0,
						PlainSize:     512,

						InlineData: data01,
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("updated plain offset", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)
			now := time.Now()

			pos00 := metabase.SegmentPosition{Part: 0, Index: 0}
			rootPieceID00 := testrand.PieceID()
			pieces00 := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey00 := testrand.Bytes(32)
			encryptedKeyNonce00 := testrand.Bytes(32)

			pos01 := metabase.SegmentPosition{Part: 0, Index: 1}
			rootPieceID01 := testrand.PieceID()
			pieces01 := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey01 := testrand.Bytes(32)
			encryptedKeyNonce01 := testrand.Bytes(32)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,

					Position:    pos00,
					RootPieceID: rootPieceID00,
					Pieces:      pieces00,

					EncryptedKey:      encryptedKey00,
					EncryptedKeyNonce: encryptedKeyNonce00,

					EncryptedSize: 1024,
					PlainSize:     512,
					PlainOffset:   0,
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,

					Position:    pos01,
					RootPieceID: rootPieceID01,
					Pieces:      pieces01,

					EncryptedKey:      encryptedKey01,
					EncryptedKeyNonce: encryptedKeyNonce01,

					EncryptedSize: 1024,
					PlainSize:     512,
					PlainOffset:   0,
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream:     obj,
					SpecificSegments: true,
					OnlySegments: []metabase.SegmentPosition{
						pos00,
						pos01,
					},
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					{
						ObjectStream: obj,
						CreatedAt:    now,
						Status:       metabase.CommittedUnversioned,
						SegmentCount: 2,

						TotalPlainSize:     1024,
						TotalEncryptedSize: 2048,
						FixedSegmentSize:   512,

						Encryption: metabasetest.DefaultEncryption,
					},
				},
				Segments: []metabase.RawSegment{
					{
						StreamID:  obj.StreamID,
						Position:  pos00,
						CreatedAt: now,

						RootPieceID:       rootPieceID00,
						EncryptedKey:      encryptedKey00,
						EncryptedKeyNonce: encryptedKeyNonce00,

						EncryptedSize: 1024,
						PlainOffset:   0,
						PlainSize:     512,

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces00,
					},
					{
						StreamID:  obj.StreamID,
						Position:  pos01,
						CreatedAt: now,

						RootPieceID:       rootPieceID01,
						EncryptedKey:      encryptedKey01,
						EncryptedKeyNonce: encryptedKeyNonce01,

						EncryptedSize: 1024,
						PlainOffset:   512,
						PlainSize:     512,

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces01,
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("fixed segment size", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)
			now := time.Now()

			pos00 := metabase.SegmentPosition{Part: 0, Index: 0}
			rootPieceID00 := testrand.PieceID()
			pieces00 := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey00 := testrand.Bytes(32)
			encryptedKeyNonce00 := testrand.Bytes(32)

			pos10 := metabase.SegmentPosition{Part: 1, Index: 0}
			rootPieceID10 := testrand.PieceID()
			pieces10 := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey10 := testrand.Bytes(32)
			encryptedKeyNonce10 := testrand.Bytes(32)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,

					Position:    pos00,
					RootPieceID: rootPieceID00,
					Pieces:      pieces00,

					EncryptedKey:      encryptedKey00,
					EncryptedKeyNonce: encryptedKeyNonce00,

					EncryptedSize: 1024,
					PlainSize:     512,
					PlainOffset:   0,
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,

					Position:    pos10,
					RootPieceID: rootPieceID10,
					Pieces:      pieces10,

					EncryptedKey:      encryptedKey10,
					EncryptedKeyNonce: encryptedKeyNonce10,

					EncryptedSize: 1024,
					PlainSize:     512,
					PlainOffset:   0,
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream:     obj,
					SpecificSegments: true,
					OnlySegments: []metabase.SegmentPosition{
						pos00,
						pos10,
					},
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					{
						ObjectStream: obj,
						CreatedAt:    now,
						Status:       metabase.CommittedUnversioned,
						SegmentCount: 2,

						TotalPlainSize:     1024,
						TotalEncryptedSize: 2048,
						FixedSegmentSize:   -1,

						Encryption: metabasetest.DefaultEncryption,
					},
				},
				Segments: []metabase.RawSegment{
					{
						StreamID:  obj.StreamID,
						Position:  pos00,
						CreatedAt: now,

						RootPieceID:       rootPieceID00,
						EncryptedKey:      encryptedKey00,
						EncryptedKeyNonce: encryptedKeyNonce00,

						EncryptedSize: 1024,
						PlainOffset:   0,
						PlainSize:     512,

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces00,
					},
					{
						StreamID:  obj.StreamID,
						Position:  pos10,
						CreatedAt: now,

						RootPieceID:       rootPieceID10,
						EncryptedKey:      encryptedKey10,
						EncryptedKeyNonce: encryptedKeyNonce10,

						EncryptedSize: 1024,
						PlainOffset:   512,
						PlainSize:     512,

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces10,
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("skipped fixed segment size", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)
			now := time.Now()

			pos00 := metabase.SegmentPosition{Part: 0, Index: 0}
			rootPieceID00 := testrand.PieceID()
			pieces00 := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey00 := testrand.Bytes(32)
			encryptedKeyNonce00 := testrand.Bytes(32)

			pos02 := metabase.SegmentPosition{Part: 0, Index: 2}
			rootPieceID02 := testrand.PieceID()
			pieces02 := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
			encryptedKey02 := testrand.Bytes(32)
			encryptedKeyNonce02 := testrand.Bytes(32)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,

					Position:    pos00,
					RootPieceID: rootPieceID00,
					Pieces:      pieces00,

					EncryptedKey:      encryptedKey00,
					EncryptedKeyNonce: encryptedKeyNonce00,

					EncryptedSize: 1024,
					PlainSize:     512,
					PlainOffset:   0,
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitSegment{
				Opts: metabase.CommitSegment{
					ObjectStream: obj,

					Position:    pos02,
					RootPieceID: rootPieceID02,
					Pieces:      pieces02,

					EncryptedKey:      encryptedKey02,
					EncryptedKeyNonce: encryptedKeyNonce02,

					EncryptedSize: 1024,
					PlainSize:     512,
					PlainOffset:   0,
					Redundancy:    metabasetest.DefaultRedundancy,
				},
			}.Check(ctx, t, db)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream:     obj,
					SpecificSegments: true,
					OnlySegments: []metabase.SegmentPosition{
						pos00,
						pos02,
					},
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					{
						ObjectStream: obj,
						CreatedAt:    now,
						Status:       metabase.CommittedUnversioned,
						SegmentCount: 2,

						TotalPlainSize:     1024,
						TotalEncryptedSize: 2048,
						FixedSegmentSize:   -1,

						Encryption: metabasetest.DefaultEncryption,
					},
				},
				Segments: []metabase.RawSegment{
					{
						StreamID:  obj.StreamID,
						Position:  pos00,
						CreatedAt: now,

						RootPieceID:       rootPieceID00,
						EncryptedKey:      encryptedKey00,
						EncryptedKeyNonce: encryptedKeyNonce00,

						EncryptedSize: 1024,
						PlainOffset:   0,
						PlainSize:     512,

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces00,
					},
					{
						StreamID:  obj.StreamID,
						Position:  pos02,
						CreatedAt: now,

						RootPieceID:       rootPieceID02,
						EncryptedKey:      encryptedKey02,
						EncryptedKeyNonce: encryptedKeyNonce02,

						EncryptedSize: 1024,
						PlainOffset:   512,
						PlainSize:     512,

						Redundancy: metabasetest.DefaultRedundancy,

						Pieces: pieces02,
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("no segments", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				},
			}.Check(ctx, t, db)
			now := time.Now()

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
				},
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					{
						ObjectStream: obj,
						CreatedAt:    now,
						Status:       metabase.CommittedUnversioned,

						Encryption: metabasetest.DefaultEncryption,
					},
				},
			}.Check(ctx, t, db)
		})
	})
}

func TestCommitObject_Encoding(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		// CommitObject selects one of two code paths to insert object data.
		// One of them updates the pending object at the specified location if it exists.
		// The other inserts a new object at the location, completely overwriting any existing one.
		// See the implementations of (TransactionAdapter).enqueueObjectCommit.

		t.Run("Commit pending object", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			testObjectEncoding(ctx, t, db, func(t *testing.T, testCase objectEncodingTestCase) metabase.ObjectStream {
				objStream := metabasetest.RandObjectStream()

				metabasetest.BeginObjectExactVersion{
					Opts: metabase.BeginObjectExactVersion{
						ObjectStream: objStream,
						Encryption:   metabasetest.DefaultEncryption,
					},
				}.Check(ctx, t, db)

				metabasetest.CommitObject{
					Opts: metabase.CommitObject{
						ObjectStream:         objStream,
						Encryption:           metabasetest.DefaultEncryption,
						Retention:            testCase.retention,
						EncryptedUserData:    testCase.userData,
						SetEncryptedMetadata: true,
					},
					ExpectVersion: objStream.Version,
				}.Check(ctx, t, db)

				return objStream
			})
		})

		t.Run("Commit new object", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			testObjectEncoding(ctx, t, db, func(t *testing.T, testCase objectEncodingTestCase) metabase.ObjectStream {
				objStream := metabasetest.RandObjectStream()

				metabasetest.BeginObjectExactVersion{
					Opts: metabase.BeginObjectExactVersion{
						ObjectStream: objStream,
						Encryption:   metabasetest.DefaultEncryption,
					},
				}.Check(ctx, t, db)

				metabasetest.CommitObject{
					Opts: metabase.CommitObject{
						ObjectStream:         objStream,
						Encryption:           metabasetest.DefaultEncryption,
						Retention:            testCase.retention,
						EncryptedUserData:    testCase.userData,
						SetEncryptedMetadata: true,
					},
					ExpectVersion: objStream.Version,
				}.Check(ctx, t, db)

				return objStream
			})
		})
	})
}

func TestCommitInlineObject(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		obj := metabasetest.RandObjectStream()
		obj.Version = 0

		for _, test := range metabasetest.InvalidObjectStreams(obj) {
			test := test
			t.Run(test.Name, func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)
				metabasetest.CommitInlineObject{
					Opts: metabase.CommitInlineObject{
						ObjectStream: test.ObjectStream,
					},
					ErrClass: test.ErrClass,
					ErrText:  test.ErrText,
				}.Check(ctx, t, db)
				metabasetest.Verify{}.Check(ctx, t, db)
			})
		}

		t.Run("invalid EncryptedMetadata", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			for i, scenario := range metabasetest.InvalidEncryptedUserDataScenarios() {
				t.Log(i)

				stream := obj
				stream.ObjectKey = metabase.ObjectKey(fmt.Sprint(i))
				opts := metabase.CommitInlineObject{
					ObjectStream:      stream,
					EncryptedUserData: scenario.EncryptedUserData,
					Encryption:        metabasetest.DefaultEncryption,

					CommitInlineSegment: metabase.CommitInlineSegment{
						ObjectStream:      obj,
						InlineData:        []byte{1, 2, 3},
						EncryptedKey:      []byte{1, 2, 3},
						EncryptedKeyNonce: []byte{1, 2, 3},
					},
				}

				metabasetest.CommitInlineObject{
					Opts:     opts,
					ErrClass: &metabase.ErrInvalidRequest,
					ErrText:  scenario.ErrText,
				}.Check(ctx, t, db)
			}

			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("invalid request", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.CommitInlineObject{
				Opts: metabase.CommitInlineObject{
					ObjectStream: obj,
					CommitInlineSegment: metabase.CommitInlineSegment{
						ObjectStream: obj,
					},
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "EncryptedKey missing",
			}.Check(ctx, t, db)

			metabasetest.CommitInlineObject{
				Opts: metabase.CommitInlineObject{
					ObjectStream: obj,
					CommitInlineSegment: metabase.CommitInlineSegment{
						ObjectStream: obj,
						InlineData:   []byte{1, 2, 3},
					},
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "EncryptedKey missing",
			}.Check(ctx, t, db)

			metabasetest.CommitInlineObject{
				Opts: metabase.CommitInlineObject{
					ObjectStream: obj,
					CommitInlineSegment: metabase.CommitInlineSegment{
						ObjectStream: obj,
						InlineData:   []byte{1, 2, 3},

						EncryptedKey: testrand.Bytes(32),
					},
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "EncryptedKeyNonce missing",
			}.Check(ctx, t, db)

			metabasetest.CommitInlineObject{
				Opts: metabase.CommitInlineObject{
					ObjectStream: obj,

					CommitInlineSegment: metabase.CommitInlineSegment{
						ObjectStream: obj,
						InlineData:   []byte{1, 2, 3},

						EncryptedKey:      testrand.Bytes(32),
						EncryptedKeyNonce: testrand.Bytes(32),

						PlainSize:   512,
						PlainOffset: -1,
					},
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "PlainOffset negative",
			}.Check(ctx, t, db)
		})

		t.Run("commit inline object", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			now1 := time.Now()
			encryptedKey := testrand.Bytes(32)
			encryptedKeyNonce := testrand.Bytes(32)
			inlineData := testrand.Bytes(100)

			object := metabasetest.CommitInlineObject{
				Opts: metabase.CommitInlineObject{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
					CommitInlineSegment: metabase.CommitInlineSegment{
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce,
						PlainSize:         512,
						InlineData:        inlineData,
					},
				},
				ExpectVersion: 1,
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(object),
				},
				Segments: []metabase.RawSegment{
					{
						StreamID:  obj.StreamID,
						CreatedAt: now1,

						RootPieceID:       storj.PieceID{},
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce,

						EncryptedSize: int32(len(inlineData)),
						PlainOffset:   0,
						PlainSize:     512,
						InlineData:    inlineData,
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("overwrite", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			// create object to override
			objA := obj

			objA.Version = 123
			metabasetest.CreateObject(ctx, t, db, objA, 2)

			objB := obj
			objB.StreamID = testrand.UUID()

			now1 := time.Now()
			encryptedKey := testrand.Bytes(32)
			encryptedKeyNonce := testrand.Bytes(32)
			inlineData := testrand.Bytes(100)

			object := metabasetest.CommitInlineObject{
				Opts: metabase.CommitInlineObject{
					ObjectStream: objB,
					Encryption:   metabasetest.DefaultEncryption,
					CommitInlineSegment: metabase.CommitInlineSegment{
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce,
						PlainSize:         512,
						InlineData:        inlineData,
					},
				},
				ExpectVersion: objA.Version,
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(object),
				},
				Segments: []metabase.RawSegment{
					{
						StreamID:  objB.StreamID,
						CreatedAt: now1,

						RootPieceID:       storj.PieceID{},
						EncryptedKey:      encryptedKey,
						EncryptedKeyNonce: encryptedKeyNonce,

						EncryptedSize: int32(len(inlineData)),
						PlainOffset:   0,
						PlainSize:     512,
						InlineData:    inlineData,
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("commit inline object versioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			now1 := time.Now()
			obj := obj

			expectedObjects := []metabase.RawObject{}
			expectedSegments := []metabase.RawSegment{}
			for i := 0; i < 3; i++ {
				encryptedKey := testrand.Bytes(32)
				encryptedKeyNonce := testrand.Bytes(32)
				inlineData := testrand.Bytes(100)

				obj.StreamID = testrand.UUID()
				expectedObjects = append(expectedObjects, metabase.RawObject(metabasetest.CommitInlineObject{
					Opts: metabase.CommitInlineObject{
						ObjectStream: obj,
						Encryption:   metabasetest.DefaultEncryption,
						CommitInlineSegment: metabase.CommitInlineSegment{
							EncryptedKey:      encryptedKey,
							EncryptedKeyNonce: encryptedKeyNonce,
							PlainSize:         512,
							InlineData:        inlineData,
						},

						Versioned: true,
					},
					ExpectVersion: metabase.Version(i + 1),
				}.Check(ctx, t, db)))

				expectedSegments = append(expectedSegments, metabase.RawSegment{
					StreamID:  obj.StreamID,
					CreatedAt: now1,

					RootPieceID:       storj.PieceID{},
					EncryptedKey:      encryptedKey,
					EncryptedKeyNonce: encryptedKeyNonce,

					EncryptedSize: int32(len(inlineData)),
					PlainOffset:   0,
					PlainSize:     512,
					InlineData:    inlineData,
				})
			}

			metabasetest.Verify{
				Objects:  expectedObjects,
				Segments: expectedSegments,
			}.Check(ctx, t, db)
		})

		commitInlineSeg := metabase.CommitInlineSegment{
			EncryptedKey:      testrand.Bytes(32),
			EncryptedKeyNonce: testrand.Bytes(32),
			PlainSize:         512,
			InlineData:        testrand.Bytes(100),
		}

		t.Run("Metadata", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object := metabasetest.CommitInlineObject{
				Opts: metabase.CommitInlineObject{
					ObjectStream:        obj,
					EncryptedUserData:   metabasetest.RandEncryptedUserDataWithChecksum(),
					Encryption:          metabasetest.DefaultEncryption,
					CommitInlineSegment: commitInlineSeg,
				},
				ExpectVersion: 1,
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: metabasetest.ObjectsToRaw(object),
				Segments: []metabase.RawSegment{{
					StreamID:          obj.StreamID,
					CreatedAt:         object.CreatedAt,
					EncryptedKeyNonce: commitInlineSeg.EncryptedKeyNonce,
					EncryptedKey:      commitInlineSeg.EncryptedKey,
					EncryptedSize:     int32(len(commitInlineSeg.InlineData)),
					PlainSize:         commitInlineSeg.PlainSize,
					InlineData:        commitInlineSeg.InlineData,
				}},
			}.Check(ctx, t, db)
		})

		t.Run("retention", func(t *testing.T) {
			t.Run("success", func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				retention := metabase.Retention{
					Mode:        storj.ComplianceMode,
					RetainUntil: time.Now().Add(time.Minute),
				}

				object := metabasetest.CommitInlineObject{
					Opts: metabase.CommitInlineObject{
						ObjectStream:        obj,
						Encryption:          metabasetest.DefaultEncryption,
						CommitInlineSegment: commitInlineSeg,
						Retention:           retention,
					},
					ExpectVersion: 1,
				}.Check(ctx, t, db)

				metabasetest.Verify{
					Objects: metabasetest.ObjectsToRaw(object),
					Segments: []metabase.RawSegment{{
						StreamID:          obj.StreamID,
						CreatedAt:         object.CreatedAt,
						EncryptedKeyNonce: commitInlineSeg.EncryptedKeyNonce,
						EncryptedKey:      commitInlineSeg.EncryptedKey,
						EncryptedSize:     int32(len(commitInlineSeg.InlineData)),
						PlainSize:         commitInlineSeg.PlainSize,
						InlineData:        commitInlineSeg.InlineData,
					}},
				}.Check(ctx, t, db)
			})

			t.Run("invalid retention configuration", func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				check := func(mode storj.RetentionMode, retainUntil time.Time, errText string) {
					metabasetest.CommitInlineObject{
						Opts: metabase.CommitInlineObject{
							ObjectStream:        obj,
							Encryption:          metabasetest.DefaultEncryption,
							CommitInlineSegment: commitInlineSeg,
							Retention: metabase.Retention{
								Mode:        mode,
								RetainUntil: retainUntil,
							},
						},
						ErrClass: &metabase.ErrInvalidRequest,
						ErrText:  errText,
					}.Check(ctx, t, db)
				}

				check(storj.ComplianceMode, time.Time{}, "retention period expiration must be set if retention mode is set")
				check(storj.NoRetention, time.Now().Add(time.Minute), "retention period expiration must not be set if retention mode is not set")
				check(storj.GovernanceMode+1, time.Now().Add(time.Minute), "invalid retention mode 3")

				metabasetest.Verify{}.Check(ctx, t, db)
			})

			t.Run("retention configuration with TTL", func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				expires := time.Now().Add(time.Minute)

				metabasetest.CommitInlineObject{
					Opts: metabase.CommitInlineObject{
						ObjectStream:        obj,
						Encryption:          metabasetest.DefaultEncryption,
						CommitInlineSegment: commitInlineSeg,
						Retention: metabase.Retention{
							Mode:        storj.ComplianceMode,
							RetainUntil: time.Now().Add(time.Minute),
						},
						ExpiresAt: &expires,
					},
					ErrClass: &metabase.ErrInvalidRequest,
					ErrText:  "ExpiresAt must not be set if Retention is set",
				}.Check(ctx, t, db)

				metabasetest.Verify{}.Check(ctx, t, db)
			})
		})

		t.Run("legal hold", func(t *testing.T) {
			t.Run("success", func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				retention := metabase.Retention{
					Mode:        storj.ComplianceMode,
					RetainUntil: time.Now().Add(time.Minute),
				}

				object := metabasetest.CommitInlineObject{
					Opts: metabase.CommitInlineObject{
						ObjectStream:        obj,
						Encryption:          metabasetest.DefaultEncryption,
						CommitInlineSegment: commitInlineSeg,
						LegalHold:           true,
						// An object's legal hold status and retention mode are stored as a
						// single value in the database. A retention period is provided here
						// to test that these properties are properly encoded.
						Retention: retention,
					},
					ExpectVersion: 1,
				}.Check(ctx, t, db)

				metabasetest.Verify{
					Objects: metabasetest.ObjectsToRaw(object),
					Segments: []metabase.RawSegment{{
						StreamID:          obj.StreamID,
						CreatedAt:         object.CreatedAt,
						EncryptedKeyNonce: commitInlineSeg.EncryptedKeyNonce,
						EncryptedKey:      commitInlineSeg.EncryptedKey,
						EncryptedSize:     int32(len(commitInlineSeg.InlineData)),
						PlainSize:         commitInlineSeg.PlainSize,
						InlineData:        commitInlineSeg.InlineData,
					}},
				}.Check(ctx, t, db)
			})

			t.Run("with TTL", func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				expires := time.Now().Add(time.Minute)

				metabasetest.CommitInlineObject{
					Opts: metabase.CommitInlineObject{
						ObjectStream:        obj,
						Encryption:          metabasetest.DefaultEncryption,
						CommitInlineSegment: commitInlineSeg,
						LegalHold:           true,
						ExpiresAt:           &expires,
					},
					ErrClass: &metabase.ErrInvalidRequest,
					ErrText:  "ExpiresAt must not be set if LegalHold is set",
				}.Check(ctx, t, db)

				metabasetest.Verify{}.Check(ctx, t, db)
			})
		})
	})
}

func TestOverwriteLockedObject(t *testing.T) {
	// This tests a case where an object is committed to an unversioned bucket, but
	// an object version with an active Object Lock configuration is already present
	// in its place. We don't expect any unversioned objects to have Object Lock
	// configurations, but we must ensure that we handle them properly in case we
	// introduce a bug that allows them to exist.
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		objStream := metabasetest.RandObjectStream()

		t.Run("CommitObject", func(t *testing.T) {
			t.Run("Active retention period", func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				lockedObj, lockedSegs := metabasetest.CreateObjectWithRetention(ctx, t, db, objStream, 1, metabase.Retention{
					Mode:        storj.ComplianceMode,
					RetainUntil: time.Now().Add(time.Hour),
				})

				beginObjStream := objStream
				beginObjStream.Version = metabase.NextVersion
				obj := metabasetest.BeginObjectNextVersion{
					Opts: metabase.BeginObjectNextVersion{
						ObjectStream: beginObjStream,
						Encryption:   metabasetest.DefaultEncryption,
					},
					Version: lockedObj.Version + 1,
				}.Check(ctx, t, db)

				metabasetest.CommitObject{
					Opts: metabase.CommitObject{
						ObjectStream: obj.ObjectStream,
					},
					ErrClass: &metabase.ErrObjectLock,
				}.Check(ctx, t, db)

				metabasetest.Verify{
					Objects:  []metabase.RawObject{metabase.RawObject(lockedObj), metabase.RawObject(obj)},
					Segments: []metabase.RawSegment{metabase.RawSegment(lockedSegs[0])},
				}.Check(ctx, t, db)
			})

			t.Run("Expired retention period", func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				lockedObj, _ := metabasetest.CreateObjectWithRetention(ctx, t, db, objStream, 1, metabase.Retention{
					Mode:        storj.ComplianceMode,
					RetainUntil: time.Now().Add(-time.Minute),
				})

				beginObjStream := objStream
				beginObjStream.Version = metabase.NextVersion
				obj := metabasetest.BeginObjectNextVersion{
					Opts: metabase.BeginObjectNextVersion{
						ObjectStream: beginObjStream,
						Encryption:   metabasetest.DefaultEncryption,
					},
					Version: lockedObj.Version + 1,
				}.Check(ctx, t, db)

				obj = metabasetest.CommitObject{
					Opts: metabase.CommitObject{
						ObjectStream: obj.ObjectStream,
					},
				}.Check(ctx, t, db)

				metabasetest.Verify{
					Objects: []metabase.RawObject{metabase.RawObject(obj)},
				}.Check(ctx, t, db)
			})
		})

		t.Run("CommitInlineObject", func(t *testing.T) {
			getExpectedInlineSegment := func(obj metabase.Object, commitInlineSeg metabase.CommitInlineSegment) metabase.RawSegment {
				return metabase.RawSegment{
					StreamID:          obj.StreamID,
					CreatedAt:         obj.CreatedAt,
					EncryptedKeyNonce: commitInlineSeg.EncryptedKeyNonce,
					EncryptedKey:      commitInlineSeg.EncryptedKey,
					EncryptedSize:     int32(len(commitInlineSeg.InlineData)),
					PlainSize:         commitInlineSeg.PlainSize,
					InlineData:        commitInlineSeg.InlineData,
				}
			}

			commitInlineSeg := metabase.CommitInlineSegment{
				EncryptedKey:      testrand.Bytes(32),
				EncryptedKeyNonce: testrand.Bytes(32),
				PlainSize:         512,
				InlineData:        testrand.Bytes(100),
			}

			t.Run("Active retention period", func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				lockedObj, lockedSegs := metabasetest.CreateObjectWithRetention(ctx, t, db, objStream, 1, metabase.Retention{
					Mode:        storj.ComplianceMode,
					RetainUntil: time.Now().Add(time.Hour),
				})

				metabasetest.CommitInlineObject{
					Opts: metabase.CommitInlineObject{
						ObjectStream:        objStream,
						Encryption:          metabasetest.DefaultEncryption,
						CommitInlineSegment: commitInlineSeg,
					},
					ErrClass: &metabase.ErrObjectLock,
				}.Check(ctx, t, db)

				metabasetest.Verify{
					Objects:  []metabase.RawObject{metabase.RawObject(lockedObj)},
					Segments: []metabase.RawSegment{metabase.RawSegment(lockedSegs[0])},
				}.Check(ctx, t, db)
			})

			t.Run("Expired retention period", func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				objStream := metabasetest.RandObjectStream()
				lockedObj, _ := metabasetest.CreateObjectWithRetention(ctx, t, db, objStream, 1, metabase.Retention{
					Mode:        storj.ComplianceMode,
					RetainUntil: time.Now().Add(-time.Minute),
				})

				objStream2 := objStream
				objStream2.StreamID = testrand.UUID()
				inlineObj := metabasetest.CommitInlineObject{
					Opts: metabase.CommitInlineObject{
						ObjectStream:        objStream2,
						Encryption:          metabasetest.DefaultEncryption,
						CommitInlineSegment: commitInlineSeg,
					},
					ExpectVersion: lockedObj.Version,
				}.Check(ctx, t, db)

				metabasetest.Verify{
					Objects:  []metabase.RawObject{metabase.RawObject(inlineObj)},
					Segments: []metabase.RawSegment{getExpectedInlineSegment(inlineObj, commitInlineSeg)},
				}.Check(ctx, t, db)
			})
		})
	})
}

func TestConditionalWrites(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		commitObject := func(t *testing.T, objStream metabase.ObjectStream, versioned bool, ifNoneMatch []string, expectedErrClass *errs.Class, expectedErrText string) metabase.Object {
			return metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: objStream,
					Versioned:    versioned,
					IfNoneMatch:  ifNoneMatch,
				},
				ErrClass: expectedErrClass,
				ErrText:  expectedErrText,
			}.Check(ctx, t, db)
		}

		createObject := func(t *testing.T, objStream metabase.ObjectStream, versioned bool, ifNoneMatch []string, expectedErrClass *errs.Class, expectedErrText string) metabase.Object {
			metabasetest.CreatePendingObject(ctx, t, db, objStream, 0)
			return commitObject(t, objStream, versioned, ifNoneMatch, expectedErrClass, expectedErrText)
		}

		commitInlineObject := func(t *testing.T, objStream metabase.ObjectStream, ifNoneMatch []string, expectedErrClass *errs.Class, expectedErrText string) {
			metabasetest.CommitInlineObject{
				Opts: metabase.CommitInlineObject{
					ObjectStream: objStream,
					Encryption:   metabasetest.DefaultEncryption,
					CommitInlineSegment: metabase.CommitInlineSegment{
						EncryptedKey:      testrand.Bytes(32),
						EncryptedKeyNonce: testrand.Bytes(32),
						PlainSize:         512,
						InlineData:        testrand.Bytes(100),
					},
					IfNoneMatch: ifNoneMatch,
				},
				ErrClass: expectedErrClass,
				ErrText:  expectedErrText,
			}.Check(ctx, t, db)
		}

		t.Run("CommitObject not implemented", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			objStream := metabasetest.RandObjectStream()
			createObject(t, objStream, false, []string{"somethingelse"}, &metabase.ErrUnimplemented, "IfNoneMatch only supports a single value of '*'")
		})

		t.Run("CommitInlineObject not implemented", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			objStream := metabasetest.RandObjectStream()

			metabasetest.CreatePendingObject(ctx, t, db, objStream, 0)
			commitInlineObject(t, objStream, []string{"somethingelse"}, &metabase.ErrUnimplemented, "IfNoneMatch only supports a single value of '*'")
		})

		t.Run("CommitObject", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			objStream := metabasetest.RandObjectStream()
			object := createObject(t, objStream, false, []string{"*"}, nil, "")

			objStream2 := objStream
			objStream2.Version++
			pending := metabasetest.CreatePendingObject(ctx, t, db, objStream2, 0)
			commitObject(t, objStream2, false, []string{"*"}, &metabase.ErrFailedPrecondition, "object already exists")

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(object),
					metabase.RawObject(pending),
				},
			}.Check(ctx, t, db)
		})

		t.Run("CommitObject versioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			objStream := metabasetest.RandObjectStream()
			object := createObject(t, objStream, true, []string{"*"}, nil, "")

			objStream2 := objStream
			objStream2.Version = object.Version + 1
			pending := metabasetest.CreatePendingObject(ctx, t, db, objStream2, 0)
			commitObject(t, objStream2, true, []string{"*"}, &metabase.ErrFailedPrecondition, "object already exists")

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(pending),
					metabase.RawObject(object),
				},
			}.Check(ctx, t, db)
		})

		t.Run("CommitObject expired", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			// Like for reads, a version that has expired doesn't exist.
			objStream := metabasetest.RandObjectStream()
			expiresAt := time.Now().Add(-time.Hour)
			metabasetest.BeginObjectExactVersion{
				Opts: metabase.BeginObjectExactVersion{
					ObjectStream: objStream,
					Encryption:   metabasetest.DefaultEncryption,
					ExpiresAt:    &expiresAt,
				},
			}.Check(ctx, t, db)
			metabasetest.CommitObject{
				Opts: metabase.CommitObject{ObjectStream: objStream, ExpiresAt: &expiresAt, Versioned: true},
			}.Check(ctx, t, db)

			objStream.Version++
			createObject(t, objStream, true, []string{"*"}, nil, "")
		})

		t.Run("DisallowDelete", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			objStream := metabasetest.RandObjectStream()
			object := createObject(t, objStream, false, []string{"*"}, nil, "")

			objStream2 := objStream
			objStream2.Version = object.Version + 1
			pending := metabasetest.CreatePendingObject(ctx, t, db, objStream2, 0)

			metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream:   objStream2,
					DisallowDelete: true,
					IfNoneMatch:    []string{"*"},
				},
				ErrClass: &metabase.ErrFailedPrecondition,
				ErrText:  "object already exists",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(object),
					metabase.RawObject(pending),
				},
			}.Check(ctx, t, db)
		})

		t.Run("CommitObject versioned delete marker", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			objStream := metabasetest.RandObjectStream()
			object := createObject(t, objStream, true, []string{"*"}, nil, "")

			now := time.Now()

			marker := objStream
			marker.Version = object.Version + 1

			metabasetest.DeleteObjectLastCommitted{
				Opts: metabase.DeleteObjectLastCommitted{
					ObjectLocation: objStream.Location(),
					Versioned:      true,
				},
				Result: metabase.DeleteObjectResult{
					Markers: []metabase.Object{
						{
							ObjectStream: marker,
							CreatedAt:    now,
							Status:       metabase.DeleteMarkerVersioned,
						},
					},
				},
				OutputMarkerStreamID: &marker.StreamID,
			}.Check(ctx, t, db)

			newObjStream := objStream
			newObjStream.Version = marker.Version + 1
			object2 := createObject(t, newObjStream, true, []string{"*"}, nil, "")

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					{
						ObjectStream: newObjStream,
						CreatedAt:    object2.CreatedAt,
						Status:       metabase.CommittedVersioned,
						Encryption:   object2.Encryption,
					},
					{
						ObjectStream: marker,
						CreatedAt:    now,
						Status:       metabase.DeleteMarkerVersioned,
					},
					{
						ObjectStream: objStream,
						CreatedAt:    object.CreatedAt,
						Status:       metabase.CommittedVersioned,
						Encryption:   object.Encryption,
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("CommitInlineObject", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			objStream := metabasetest.RandObjectStream()
			object := createObject(t, objStream, false, []string{"*"}, nil, "")
			commitInlineObject(t, objStream, []string{"*"}, &metabase.ErrFailedPrecondition, "object already exists")

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(object),
				},
			}.Check(ctx, t, db)
		})

		t.Run("CopyObject", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			projectID := testrand.UUID()

			srcObjStream := metabasetest.RandObjectStream()
			srcObjStream.ProjectID = projectID
			srcObject := createObject(t, srcObjStream, false, nil, nil, "")

			dstObjStream := metabasetest.RandObjectStream()
			dstObjStream.ProjectID = projectID
			dstObject := createObject(t, dstObjStream, false, nil, nil, "")

			metabasetest.FinishCopyObject{
				Opts: metabase.FinishCopyObject{
					ObjectStream:          srcObject.ObjectStream,
					NewStreamID:           dstObjStream.StreamID,
					NewBucket:             dstObjStream.BucketName,
					NewEncryptedObjectKey: dstObjStream.ObjectKey,
					NewEncryptedUserData: metabase.EncryptedUserData{
						EncryptedMetadataNonce:        testrand.Nonce().Bytes(),
						EncryptedMetadataEncryptedKey: testrand.Bytes(32),
					},
					IfNoneMatch: []string{"*"},
				},
				ErrClass: &metabase.ErrFailedPrecondition,
				ErrText:  "object already exists",
			}.Check(ctx, t, db)

			metabasetest.Verify{
				Objects: []metabase.RawObject{
					metabase.RawObject(srcObject),
					metabase.RawObject(dstObject),
				},
			}.Check(ctx, t, db)
		})

	})
}

// bucketVersionings are the bucket versioning states that deletions behave differently in.
var bucketVersionings = []struct {
	name                 string
	versioned, suspended bool
}{
	{name: "unversioned"},
	{name: "versioned", versioned: true},
	{name: "suspended", suspended: true},
}

func TestConditionalWritesIfMatch(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		// another returns a stream at the same location as obj, with a new stream ID and a
		// version higher than any used before at it.
		nextVersion := metabase.Version(1000)
		another := func(obj metabase.ObjectStream) metabase.ObjectStream {
			nextVersion++
			obj.Version = nextVersion
			obj.StreamID = testrand.UUID()
			return obj
		}

		// commit commits a new pending object at obj with the condition IfMatch.StreamID.
		commit := func(t *testing.T, obj metabase.ObjectStream, versioned bool, ifMatch uuid.UUID, errClass *errs.Class) metabase.Object {
			metabasetest.CreatePendingObject(ctx, t, db, obj, 0)
			return metabasetest.CommitObject{
				Opts: metabase.CommitObject{
					ObjectStream: obj,
					Versioned:    versioned,
					IfMatch:      metabase.IfMatch{StreamID: ifMatch},
				},
				ErrClass: errClass,
			}.Check(ctx, t, db)
		}

		// requireLatest checks that object is the latest committed version at its location.
		requireLatest := func(t *testing.T, object metabase.Object) {
			metabasetest.GetObjectLastCommitted{
				Opts:   metabase.GetObjectLastCommitted{ObjectLocation: object.Location()},
				Result: object,
			}.Check(ctx, t, db)
		}

		// requireMissing checks that there's no committed version at loc.
		requireMissing := func(t *testing.T, loc metabase.ObjectLocation) {
			metabasetest.GetObjectLastCommitted{
				Opts:     metabase.GetObjectLastCommitted{ObjectLocation: loc},
				ErrClass: &metabase.ErrObjectNotFound,
			}.Check(ctx, t, db)
		}

		// markerAt returns the delete marker that deleting the object at loc adds, with the
		// stream ID and version that the steps leave out.
		markerAt := func(loc metabase.ObjectLocation, status metabase.ObjectStatus) metabase.Object {
			return metabase.Object{
				ObjectStream: metabase.ObjectStream{ProjectID: loc.ProjectID, BucketName: loc.BucketName, ObjectKey: loc.ObjectKey},
				CreatedAt:    time.Now(),
				Status:       status,
			}
		}

		// deleteVersioned deletes the latest version at loc in a versioned bucket, and returns the
		// delete marker that the deletion adds.
		deleteVersioned := func(t *testing.T, loc metabase.ObjectLocation) metabase.Object {
			return metabasetest.DeleteObjectLastCommitted{
				Opts: metabase.DeleteObjectLastCommitted{
					ObjectLocation: loc,
					Versioned:      true,
				},
				Result: metabase.DeleteObjectResult{
					Markers: []metabase.Object{markerAt(loc, metabase.DeleteMarkerVersioned)},
				},
			}.Check(ctx, t, db).Markers[0]
		}

		for _, versioned := range []bool{false, true} {
			name := "unversioned"
			if versioned {
				name = "versioned"
			}

			t.Run("CommitObject "+name, func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				first := commit(t, metabasetest.RandObjectStream(), versioned, uuid.UUID{}, nil)

				// There's no object at another location.
				commit(t, metabasetest.RandObjectStream(), versioned, first.StreamID, &metabase.ErrObjectNotFound)

				// Another stream ID doesn't match.
				commit(t, another(first.ObjectStream), versioned, testrand.UUID(), &metabase.ErrFailedPrecondition)
				requireLatest(t, first)

				second := commit(t, another(first.ObjectStream), versioned, first.StreamID, nil)
				requireLatest(t, second)

				// The first version is no longer the latest.
				commit(t, another(first.ObjectStream), versioned, first.StreamID, &metabase.ErrFailedPrecondition)
				requireLatest(t, second)
			})
		}

		t.Run("CommitObject recreated at the same version", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			// An object that's deleted and written again can get the same version, so only the
			// stream ID tells the two apart.
			first := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 0)
			_, err := db.DeleteObjectLastCommitted(ctx, metabase.DeleteObjectLastCommitted{ObjectLocation: first.Location()})
			require.NoError(t, err)
			stream := first.ObjectStream
			stream.StreamID = testrand.UUID()
			recreated := metabasetest.CreateObject(ctx, t, db, stream, 0)
			require.Equal(t, first.Version, recreated.Version)

			commit(t, another(first.ObjectStream), false, first.StreamID, &metabase.ErrFailedPrecondition)
			requireLatest(t, recreated)
			requireLatest(t, commit(t, another(first.ObjectStream), false, recreated.StreamID, nil))
		})

		t.Run("CommitObject delete marker", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object := metabasetest.CreateObjectVersioned(ctx, t, db, metabasetest.RandObjectStream(), 0)
			marker := deleteVersioned(t, object.Location())

			// A delete marker never matches, not even its own stream ID.
			commit(t, another(object.ObjectStream), true, object.StreamID, &metabase.ErrObjectNotFound)
			commit(t, another(object.ObjectStream), true, marker.StreamID, &metabase.ErrObjectNotFound)
			requireMissing(t, object.Location())
		})

		t.Run("CommitObject IfMatch", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			commitExists := func(t *testing.T, obj metabase.ObjectStream, errClass *errs.Class) metabase.Object {
				metabasetest.CreatePendingObject(ctx, t, db, obj, 0)
				return metabasetest.CommitObject{
					Opts: metabase.CommitObject{
						ObjectStream: obj,
						Versioned:    true,
						IfMatch:      metabase.IfMatch{Exists: true},
					},
					ErrClass: errClass,
				}.Check(ctx, t, db)
			}

			obj := metabasetest.RandObjectStream()
			commitExists(t, obj, &metabase.ErrObjectNotFound)

			object := metabasetest.CreateObjectVersioned(ctx, t, db, another(obj), 0)
			requireLatest(t, commitExists(t, another(obj), nil))

			deleteVersioned(t, object.Location())
			commitExists(t, another(obj), &metabase.ErrObjectNotFound)
		})

		t.Run("CommitObject expired", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			// createExpired creates a version at obj in a versioned bucket that has expired.
			createExpired := func(t *testing.T, obj metabase.ObjectStream) {
				expiresAt := time.Now().Add(-time.Hour)
				metabasetest.BeginObjectExactVersion{
					Opts: metabase.BeginObjectExactVersion{
						ObjectStream: obj,
						Encryption:   metabasetest.DefaultEncryption,
						ExpiresAt:    &expiresAt,
					},
				}.Check(ctx, t, db)
				metabasetest.CommitObject{
					Opts: metabase.CommitObject{ObjectStream: obj, ExpiresAt: &expiresAt, Versioned: true},
				}.Check(ctx, t, db)
			}

			commitExists := func(t *testing.T, obj metabase.ObjectStream, errClass *errs.Class) metabase.Object {
				metabasetest.CreatePendingObject(ctx, t, db, obj, 0)
				return metabasetest.CommitObject{
					Opts: metabase.CommitObject{
						ObjectStream: obj,
						Versioned:    true,
						IfMatch:      metabase.IfMatch{Exists: true},
					},
					ErrClass: errClass,
				}.Check(ctx, t, db)
			}

			// An expired version doesn't exist.
			obj := metabasetest.RandObjectStream()
			createExpired(t, another(obj))
			commitExists(t, another(obj), &metabase.ErrObjectNotFound)

			// The latest version that hasn't expired is the one that matches.
			first := commit(t, another(obj), true, uuid.UUID{}, nil)
			createExpired(t, another(obj))
			second := commit(t, another(obj), true, first.StreamID, nil)
			requireLatest(t, second)
		})

		t.Run("CommitInlineObject", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 0)

			commitInline := func(ifMatch uuid.UUID, errClass *errs.Class) metabase.Object {
				return metabasetest.CommitInlineObject{
					Opts: metabase.CommitInlineObject{
						ObjectStream: another(object.ObjectStream),
						Encryption:   metabasetest.DefaultEncryption,
						CommitInlineSegment: metabase.CommitInlineSegment{
							EncryptedKey:      testrand.Bytes(32),
							EncryptedKeyNonce: testrand.Bytes(32),
							PlainSize:         512,
							InlineData:        testrand.Bytes(100),
						},
						IfMatch: metabase.IfMatch{StreamID: ifMatch},
					},
					ErrClass: errClass,
				}.Check(ctx, t, db)
			}

			commitInline(testrand.UUID(), &metabase.ErrFailedPrecondition)
			requireLatest(t, object)

			requireLatest(t, commitInline(object.StreamID, nil))
		})

		t.Run("FinishCopyObject", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			projectID := testrand.UUID()

			srcStream := metabasetest.RandObjectStream()
			srcStream.ProjectID = projectID
			src := metabasetest.CreateObject(ctx, t, db, srcStream, 0)

			dstStream := metabasetest.RandObjectStream()
			dstStream.ProjectID = projectID
			dst := metabasetest.CreateObject(ctx, t, db, dstStream, 0)

			finishCopy := func(ifMatch uuid.UUID) *metabase.FinishCopyObject {
				return &metabase.FinishCopyObject{
					ObjectStream:          src.ObjectStream,
					NewStreamID:           testrand.UUID(),
					NewBucket:             dst.BucketName,
					NewEncryptedObjectKey: dst.ObjectKey,
					NewEncryptedUserData: metabase.EncryptedUserData{
						EncryptedMetadataNonce:        testrand.Nonce().Bytes(),
						EncryptedMetadataEncryptedKey: testrand.Bytes(32),
					},
					IfMatch: metabase.IfMatch{StreamID: ifMatch},
				}
			}

			// The source's stream ID doesn't match the destination.
			metabasetest.FinishCopyObject{
				Opts:     *finishCopy(src.StreamID),
				ErrClass: &metabase.ErrFailedPrecondition,
			}.Check(ctx, t, db)
			requireLatest(t, dst)

			copied, _, _ := metabasetest.CreateObjectCopy{
				OriginalObject: src,
				FinishObject:   finishCopy(dst.StreamID),
			}.Run(ctx, t, db)
			requireLatest(t, copied)
		})

		for _, tc := range bucketVersionings {
			t.Run("DeleteObjectLastCommitted "+tc.name, func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				var object metabase.Object
				if tc.versioned {
					object = metabasetest.CreateObjectVersioned(ctx, t, db, metabasetest.RandObjectStream(), 2)
				} else {
					object = metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 2)
				}

				deleteObject := func(ifMatch uuid.UUID) metabasetest.DeleteObjectLastCommitted {
					return metabasetest.DeleteObjectLastCommitted{
						Opts: metabase.DeleteObjectLastCommitted{
							ObjectLocation: object.Location(),
							Versioned:      tc.versioned,
							Suspended:      tc.suspended,
							IfMatch:        metabase.IfMatch{StreamID: ifMatch},
						},
					}
				}

				step := deleteObject(testrand.UUID())
				step.ErrClass = &metabase.ErrFailedPrecondition
				step.Check(ctx, t, db)
				requireLatest(t, object)

				step = deleteObject(object.StreamID)
				switch {
				case tc.versioned:
					step.Result = metabase.DeleteObjectResult{
						Markers: []metabase.Object{markerAt(object.Location(), metabase.DeleteMarkerVersioned)},
					}
				case tc.suspended:
					step.Result = metabase.DeleteObjectResult{
						Removed:             []metabase.Object{object},
						Markers:             []metabase.Object{markerAt(object.Location(), metabase.DeleteMarkerUnversioned)},
						DeletedSegmentCount: 2,
					}
				default:
					step.Result = metabase.DeleteObjectResult{Removed: []metabase.Object{object}, DeletedSegmentCount: 2}
				}
				result := step.Check(ctx, t, db)

				if tc.versioned || tc.suspended {
					// The latest version is now a delete marker, which never matches.
					for _, streamID := range []uuid.UUID{result.Markers[0].StreamID, object.StreamID} {
						step = deleteObject(streamID)
						step.ErrClass = &metabase.ErrObjectNotFound
						step.Check(ctx, t, db)
					}
				} else {
					step = deleteObject(object.StreamID)
					step.ErrClass = &metabase.ErrObjectNotFound
					step.Check(ctx, t, db)
					metabasetest.Verify{}.Check(ctx, t, db)
				}
				requireMissing(t, object.Location())
			})
		}

		for _, tc := range bucketVersionings {
			t.Run("DeleteObjectLastCommitted IfMatch * "+tc.name, func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				obj := metabasetest.RandObjectStream()
				deleteExisting := func(errClass *errs.Class) metabasetest.DeleteObjectLastCommitted {
					return metabasetest.DeleteObjectLastCommitted{
						Opts: metabase.DeleteObjectLastCommitted{
							ObjectLocation: obj.Location(),
							Versioned:      tc.versioned,
							Suspended:      tc.suspended,
							IfMatch:        metabase.IfMatch{Exists: true},
						},
						ErrClass: errClass,
					}
				}

				deleteExisting(&metabase.ErrObjectNotFound).Check(ctx, t, db)

				var object metabase.Object
				if tc.versioned {
					object = metabasetest.CreateObjectVersioned(ctx, t, db, obj, 0)
				} else {
					object = metabasetest.CreateObject(ctx, t, db, obj, 0)
				}

				step := deleteExisting(nil)
				switch {
				case tc.versioned:
					step.Result = metabase.DeleteObjectResult{
						Markers: []metabase.Object{markerAt(object.Location(), metabase.DeleteMarkerVersioned)},
					}
				case tc.suspended:
					step.Result = metabase.DeleteObjectResult{
						Removed: []metabase.Object{object},
						Markers: []metabase.Object{markerAt(object.Location(), metabase.DeleteMarkerUnversioned)},
					}
				default:
					step.Result = metabase.DeleteObjectResult{Removed: []metabase.Object{object}}
				}
				step.Check(ctx, t, db)

				// The latest version is now a delete marker, or there's none.
				deleteExisting(&metabase.ErrObjectNotFound).Check(ctx, t, db)
				if !tc.versioned && !tc.suspended {
					metabasetest.Verify{}.Check(ctx, t, db)
				}
				requireMissing(t, object.Location())
			})
		}

		for _, tc := range bucketVersionings {
			t.Run("DeleteObjects "+tc.name, func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				projectID, bucketName := testrand.UUID(), metabase.BucketName(testrand.BucketName())
				create := func() metabase.Object {
					obj := metabasetest.RandObjectStream()
					obj.ProjectID, obj.BucketName = projectID, bucketName
					if tc.versioned {
						return metabasetest.CreateObjectVersioned(ctx, t, db, obj, 0)
					}
					return metabasetest.CreateObject(ctx, t, db, obj, 0)
				}
				matching, mismatching := create(), create()

				stale := testrand.UUID()
				metabasetest.DeleteObjects{
					Opts: metabase.DeleteObjects{
						ProjectID:  projectID,
						BucketName: bucketName,
						Versioned:  tc.versioned,
						Suspended:  tc.suspended,
						Items:      []metabase.DeleteObjectsItem{{ObjectKey: mismatching.ObjectKey, IfMatch: metabase.IfMatch{StreamID: stale}}},
					},
					Result: metabase.DeleteObjectsResult{
						Items: []metabase.DeleteObjectsResultItem{{
							ObjectKey:        mismatching.ObjectKey,
							RequestedIfMatch: metabase.IfMatch{StreamID: stale},
							Status:           storj.DeleteObjectsStatusPreconditionFailed,
						}},
					},
				}.Check(ctx, t, db)
				requireLatest(t, mismatching)

				item := metabase.DeleteObjectsResultItem{
					ObjectKey:        matching.ObjectKey,
					RequestedIfMatch: metabase.IfMatch{StreamID: matching.StreamID},
					Status:           storj.DeleteObjectsStatusOK,
				}
				if !tc.versioned {
					item.Removed = &metabase.DeleteObjectsInfo{
						StreamVersionID:    matching.StreamVersionID(),
						Status:             metabase.CommittedUnversioned,
						CreatedAt:          matching.CreatedAt,
						TotalEncryptedSize: matching.TotalEncryptedSize,
					}
				}
				if tc.versioned || tc.suspended {
					// The step leaves out the marker's stream ID and creation time.
					item.Marker = &metabase.DeleteObjectsInfo{
						StreamVersionID: metabase.NewStreamVersionID(matching.Version+1, uuid.UUID{}),
						Status:          metabase.DeleteMarkerVersioned,
					}
					if tc.suspended {
						item.Marker.Status = metabase.DeleteMarkerUnversioned
					}
				}
				metabasetest.DeleteObjects{
					Opts: metabase.DeleteObjects{
						ProjectID:  projectID,
						BucketName: bucketName,
						Versioned:  tc.versioned,
						Suspended:  tc.suspended,
						Items:      []metabase.DeleteObjectsItem{{ObjectKey: matching.ObjectKey, IfMatch: metabase.IfMatch{StreamID: matching.StreamID}}},
					},
					Result: metabase.DeleteObjectsResult{Items: []metabase.DeleteObjectsResultItem{item}},
				}.Check(ctx, t, db)
				requireMissing(t, matching.Location())

				if !tc.versioned && !tc.suspended {
					metabasetest.Verify{Objects: []metabase.RawObject{metabase.RawObject(mismatching)}}.Check(ctx, t, db)
				}
			})
		}

		t.Run("DeleteObjects items for one key", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			deleteObjects := func(object metabase.Object, items ...metabase.DeleteObjectsItem) []metabase.DeleteObjectsResultItem {
				result, err := db.DeleteObjects(ctx, metabase.DeleteObjects{
					ProjectID:  object.ProjectID,
					BucketName: object.BucketName,
					Versioned:  true,
					Items:      items,
				})
				require.NoError(t, err)
				return result.Items
			}

			// Like S3, only the first item for the latest version counts.
			object := metabasetest.CreateObjectVersioned(ctx, t, db, metabasetest.RandObjectStream(), 0)
			stale := metabase.IfMatch{StreamID: testrand.UUID()}
			results := deleteObjects(object,
				metabase.DeleteObjectsItem{ObjectKey: object.ObjectKey, IfMatch: stale},
				metabase.DeleteObjectsItem{ObjectKey: object.ObjectKey},
			)
			require.Len(t, results, 1)
			require.Equal(t, stale, results[0].RequestedIfMatch)
			require.Equal(t, storj.DeleteObjectsStatusPreconditionFailed, results[0].Status)
			requireLatest(t, object)

			results = deleteObjects(object,
				metabase.DeleteObjectsItem{ObjectKey: object.ObjectKey},
				metabase.DeleteObjectsItem{ObjectKey: object.ObjectKey, IfMatch: stale},
			)
			require.Len(t, results, 1)
			require.Zero(t, results[0].RequestedIfMatch)
			require.Equal(t, storj.DeleteObjectsStatusOK, results[0].Status)
			require.NotNil(t, results[0].Marker)
			requireMissing(t, object.Location())

			// Like S3, a condition is checked against the latest version before an exact version
			// item deletes it, whatever their order.
			older := metabasetest.CreateObjectVersioned(ctx, t, db, metabasetest.RandObjectStream(), 0)
			latest := metabasetest.CreateObjectVersioned(ctx, t, db, another(older.ObjectStream), 0)
			results = deleteObjects(older,
				metabase.DeleteObjectsItem{ObjectKey: older.ObjectKey, StreamVersionID: latest.StreamVersionID()},
				metabase.DeleteObjectsItem{ObjectKey: older.ObjectKey, IfMatch: metabase.IfMatch{StreamID: older.StreamID}},
			)
			require.Len(t, results, 2)
			for _, result := range results {
				if result.RequestedIfMatch.IsZero() {
					require.Equal(t, storj.DeleteObjectsStatusOK, result.Status)
				} else {
					require.Equal(t, storj.DeleteObjectsStatusPreconditionFailed, result.Status)
				}
			}
			requireLatest(t, older)

			// The condition matches the version that the other item deletes, so both succeed, and
			// the delete marker is all that's left.
			results = deleteObjects(older,
				metabase.DeleteObjectsItem{ObjectKey: older.ObjectKey, StreamVersionID: older.StreamVersionID()},
				metabase.DeleteObjectsItem{ObjectKey: older.ObjectKey, IfMatch: metabase.IfMatch{StreamID: older.StreamID}},
			)
			require.Len(t, results, 2)
			for _, result := range results {
				require.Equal(t, storj.DeleteObjectsStatusOK, result.Status)
			}

			objects, err := db.TestingAllObjects(ctx)
			require.NoError(t, err)
			var left []metabase.ObjectStatus
			for _, object := range objects {
				if object.Location() == older.Location() {
					left = append(left, object.Status)
				}
			}
			require.Equal(t, []metabase.ObjectStatus{metabase.DeleteMarkerVersioned}, left)
		})

		for _, tc := range bucketVersionings {
			t.Run("DeleteObjectLastCommitted expired "+tc.name, func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				obj := metabasetest.RandObjectStream()
				expiresAt := time.Now().Add(-time.Hour)
				metabasetest.BeginObjectExactVersion{
					Opts: metabase.BeginObjectExactVersion{
						ObjectStream: obj,
						Encryption:   metabasetest.DefaultEncryption,
						ExpiresAt:    &expiresAt,
					},
				}.Check(ctx, t, db)
				object := metabasetest.CommitObject{
					Opts: metabase.CommitObject{ObjectStream: obj, ExpiresAt: &expiresAt, Versioned: tc.versioned},
				}.Check(ctx, t, db)

				// An expired version doesn't exist.
				for _, ifMatch := range []metabase.IfMatch{{Exists: true}, {StreamID: object.StreamID}} {
					metabasetest.DeleteObjectLastCommitted{
						Opts: metabase.DeleteObjectLastCommitted{
							ObjectLocation: object.Location(),
							Versioned:      tc.versioned,
							Suspended:      tc.suspended,
							IfMatch:        ifMatch,
						},
						ErrClass: &metabase.ErrObjectNotFound,
					}.Check(ctx, t, db)
				}
				metabasetest.Verify{Objects: []metabase.RawObject{metabase.RawObject(object)}}.Check(ctx, t, db)
			})
		}

		t.Run("DeleteObjects invalid retention", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object, _ := metabasetest.CreateObjectWithRetention(ctx, t, db, metabasetest.RandObjectStream(), 0, metabase.Retention{
				Mode:        storj.ComplianceMode,
				RetainUntil: time.Now().Add(time.Hour),
			})
			rawDB := db.ChooseAdapter(object.ProjectID).(interface{ UnderlyingDB() tagsql.DB }).UnderlyingDB()
			_, err := rawDB.ExecContext(ctx, `UPDATE objects SET retain_until = NULL`)
			require.NoError(t, err)

			// Invalid retention protects the object, which fails the item rather than the batch.
			result, err := db.DeleteObjects(ctx, metabase.DeleteObjects{
				ProjectID:  object.ProjectID,
				BucketName: object.BucketName,
				Items:      []metabase.DeleteObjectsItem{{ObjectKey: object.ObjectKey, IfMatch: metabase.IfMatch{Exists: true}}},
			})
			require.NoError(t, err)
			require.Len(t, result.Items, 1)
			require.Equal(t, storj.DeleteObjectsStatusLocked, result.Items[0].Status)

			// Reading the object fails on its retention, so it's counted instead.
			var count int
			require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects`).Scan(&count))
			require.Equal(t, 1, count)
		})

		t.Run("DeleteObjects invalid", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 0)

			metabasetest.DeleteObjects{
				Opts: metabase.DeleteObjects{
					ProjectID:  object.ProjectID,
					BucketName: object.BucketName,
					Items: []metabase.DeleteObjectsItem{{
						ObjectKey:       object.ObjectKey,
						StreamVersionID: object.StreamVersionID(),
						IfMatch:         metabase.IfMatch{StreamID: object.StreamID},
					}},
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "Items[0]: a condition must not be set with StreamVersionID",
			}.Check(ctx, t, db)

			metabasetest.Verify{Objects: []metabase.RawObject{metabase.RawObject(object)}}.Check(ctx, t, db)
		})
	})
}

// TestConditionalRace checks that conditional writes and deletes are atomic: operations that race
// for an object behave as if they ran one at a time, so of those conditional on the same state,
// only one succeeds, and none succeeds against a state that a concurrent write replaced.
//
// Every write waits after reading the object's state, which makes the racing operations overlap.
func TestConditionalRace(t *testing.T) {
	const (
		racers = 6
		rounds = 8
	)

	var config metainfo.Config
	cfgstruct.Bind(pflag.NewFlagSet("", pflag.PanicOnError), &config, cfgstruct.UseTestDefaults())

	metabasetest.RunWithConfig(t, metabase.Config{
		ApplicationName:            "satellite-metabase-test",
		MinPartSize:                config.MinPartSize,
		MaxNumberOfParts:           config.MaxNumberOfParts,
		TestingAfterPrecommitQuery: func(metabase.ObjectStream) { time.Sleep(10 * time.Millisecond) },
	}, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		// race runs the operations at once and returns their errors.
		race := func(ops ...func() error) []error {
			errs := make([]error, len(ops))
			// The operations wait for start, so that they run as close together as possible.
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i, op := range ops {
				wg.Go(func() {
					<-start
					errs[i] = op()
				})
			}
			close(start)
			wg.Wait()
			return errs
		}

		// failedCondition returns whether err is an operation failing its condition, rather than
		// failing another way.
		failedCondition := func(err error) bool {
			return metabase.ErrFailedPrecondition.Has(err) || metabase.ErrObjectNotFound.Has(err)
		}

		// succeeded returns how many of errs are nil, and fails the test for errors other than
		// failed conditions.
		succeeded := func(t *testing.T, errs []error) int {
			var n int
			for _, err := range errs {
				if err == nil {
					n++
					continue
				}
				assert.Truef(t, failedCondition(err), "unexpected error: %v", err)
			}
			return n
		}

		create := func(t *testing.T, versioned bool) metabase.Object {
			if versioned {
				return metabasetest.CreateObjectVersioned(ctx, t, db, metabasetest.RandObjectStream(), 0)
			}
			return metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 0)
		}

		// pendings creates n pending objects at the location of obj, with versions after it.
		pendings := func(t *testing.T, obj metabase.ObjectStream, n int) []metabase.ObjectStream {
			streams := make([]metabase.ObjectStream, n)
			for i := range streams {
				streams[i] = obj
				streams[i].Version = obj.Version + metabase.Version(i+1)
				streams[i].StreamID = testrand.UUID()
				metabasetest.CreatePendingObject(ctx, t, db, streams[i], 0)
			}
			return streams
		}

		commit := func(stream metabase.ObjectStream, versioned bool, ifMatch uuid.UUID, ifNoneMatch []string) func() error {
			return func() error {
				_, err := db.CommitObject(ctx, metabase.CommitObject{
					ObjectStream: stream,
					Versioned:    versioned,
					IfMatch:      metabase.IfMatch{StreamID: ifMatch},
					IfNoneMatch:  ifNoneMatch,
				})
				return err
			}
		}

		commitInline := func(stream metabase.ObjectStream, versioned bool, ifMatch uuid.UUID, ifNoneMatch []string) func() error {
			return func() error {
				_, err := db.CommitInlineObject(ctx, metabase.CommitInlineObject{
					ObjectStream: stream,
					Encryption:   metabasetest.DefaultEncryption,
					CommitInlineSegment: metabase.CommitInlineSegment{
						EncryptedKey:      testrand.Bytes(32),
						EncryptedKeyNonce: testrand.Bytes(32),
						PlainSize:         16,
						InlineData:        testrand.Bytes(16),
					},
					Versioned:   versioned,
					IfMatch:     metabase.IfMatch{StreamID: ifMatch},
					IfNoneMatch: ifNoneMatch,
				})
				return err
			}
		}

		// inlineStreams returns n streams at the location of obj, for inline commits, which like
		// the satellite's don't choose a version.
		inlineStreams := func(obj metabase.ObjectStream, n int) []metabase.ObjectStream {
			streams := make([]metabase.ObjectStream, n)
			for i := range streams {
				streams[i] = obj
				streams[i].Version = 0
				streams[i].StreamID = testrand.UUID()
			}
			return streams
		}

		latest := func(t *testing.T, loc metabase.ObjectLocation) (metabase.Object, bool) {
			object, err := db.GetObjectLastCommitted(ctx, metabase.GetObjectLastCommitted{ObjectLocation: loc})
			if metabase.ErrObjectNotFound.Has(err) {
				return metabase.Object{}, false
			}
			require.NoError(t, err)
			return object, true
		}

		run := func(t *testing.T, name string, round func(t *testing.T)) {
			t.Run(name, func(t *testing.T) {
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)
				for range rounds {
					round(t)
				}
			})
		}

		exactlyOne := func(t *testing.T, errs []error) {
			assert.Equal(t, 1, succeeded(t, errs), "racing operations that succeeded")
		}

		for _, versioned := range []bool{false, true} {
			suffix := " unversioned"
			if versioned {
				suffix = " versioned"
			}

			// Operations conditional on the same state: exactly one succeeds.

			run(t, "CommitObject IfMatchStreamID"+suffix, func(t *testing.T) {
				first := create(t, versioned)
				var ops []func() error
				for _, stream := range pendings(t, first.ObjectStream, racers) {
					ops = append(ops, commit(stream, versioned, first.StreamID, nil))
				}
				exactlyOne(t, race(ops...))
			})

			run(t, "CommitObject IfNoneMatch"+suffix, func(t *testing.T) {
				obj := metabasetest.RandObjectStream()
				var ops []func() error
				for _, stream := range pendings(t, obj, racers) {
					ops = append(ops, commit(stream, versioned, uuid.UUID{}, []string{"*"}))
				}
				exactlyOne(t, race(ops...))
			})

			run(t, "CommitInlineObject IfNoneMatch"+suffix, func(t *testing.T) {
				// There's no row at the location to lock.
				var ops []func() error
				for _, stream := range inlineStreams(metabasetest.RandObjectStream(), racers) {
					ops = append(ops, commitInline(stream, versioned, uuid.UUID{}, []string{"*"}))
				}
				exactlyOne(t, race(ops...))
			})

			run(t, "CommitInlineObject IfMatchStreamID"+suffix, func(t *testing.T) {
				first := create(t, versioned)
				var ops []func() error
				for _, stream := range inlineStreams(first.ObjectStream, racers) {
					ops = append(ops, commitInline(stream, versioned, first.StreamID, nil))
				}
				exactlyOne(t, race(ops...))
			})

			run(t, "FinishCopyObject IfMatchStreamID"+suffix, func(t *testing.T) {
				src := create(t, versioned)
				dstStream := metabasetest.RandObjectStream()
				dstStream.ProjectID = src.ProjectID
				var dst metabase.Object
				if versioned {
					dst = metabasetest.CreateObjectVersioned(ctx, t, db, dstStream, 0)
				} else {
					dst = metabasetest.CreateObject(ctx, t, db, dstStream, 0)
				}
				var ops []func() error
				for range racers {
					ops = append(ops, func() error {
						_, err := db.FinishCopyObject(ctx, metabase.FinishCopyObject{
							ObjectStream:          src.ObjectStream,
							NewStreamID:           testrand.UUID(),
							NewBucket:             dst.BucketName,
							NewEncryptedObjectKey: dst.ObjectKey,
							NewVersioned:          versioned,
							NewEncryptedUserData: metabase.EncryptedUserData{
								EncryptedMetadataNonce:        testrand.Nonce().Bytes(),
								EncryptedMetadataEncryptedKey: testrand.Bytes(32),
							},
							IfMatch: metabase.IfMatch{StreamID: dst.StreamID},
						})
						return err
					})
				}
				exactlyOne(t, race(ops...))
			})

			// Conditional operations against unconditional ones: the result must be one that the
			// operations would have in some order, one at a time.

			run(t, "CommitObject IfMatchStreamID against unconditional CommitObject"+suffix, func(t *testing.T) {
				first := create(t, versioned)
				streams := pendings(t, first.ObjectStream, racers)
				unconditional := streams[0]
				ops := []func() error{commit(unconditional, versioned, uuid.UUID{}, nil)}
				for _, stream := range streams[1:] {
					ops = append(ops, commit(stream, versioned, first.StreamID, nil))
				}
				errs := race(ops...)
				require.NoError(t, errs[0], "unconditional commit")
				assert.LessOrEqual(t, succeeded(t, errs[1:]), 1, "conditional commits that succeeded")
				// A conditional commit either came first, or failed, so the unconditional one is
				// the latest.
				object, ok := latest(t, first.Location())
				require.True(t, ok)
				assert.Equal(t, unconditional.StreamID, object.StreamID, "a conditional commit committed after the unconditional one")
			})

			run(t, "CommitInlineObject IfNoneMatch against unconditional CommitInlineObject"+suffix, func(t *testing.T) {
				// There's no row at the location to lock.
				streams := inlineStreams(metabasetest.RandObjectStream(), racers)
				unconditional := streams[0]
				ops := []func() error{commitInline(unconditional, versioned, uuid.UUID{}, nil)}
				for _, stream := range streams[1:] {
					ops = append(ops, commitInline(stream, versioned, uuid.UUID{}, []string{"*"}))
				}
				errs := race(ops...)
				require.NoError(t, errs[0], "unconditional commit")
				assert.LessOrEqual(t, succeeded(t, errs[1:]), 1, "conditional commits that succeeded")
				object, ok := latest(t, unconditional.Location())
				require.True(t, ok)
				assert.Equal(t, unconditional.StreamID, object.StreamID, "a conditional commit committed after the unconditional one")
			})

			run(t, "CommitObject IfNoneMatch against unconditional CommitObject"+suffix, func(t *testing.T) {
				// There's no committed object at the location, only the pending ones.
				streams := pendings(t, metabasetest.RandObjectStream(), racers)
				unconditional := streams[0]
				ops := []func() error{commit(unconditional, versioned, uuid.UUID{}, nil)}
				for _, stream := range streams[1:] {
					ops = append(ops, commit(stream, versioned, uuid.UUID{}, []string{"*"}))
				}
				errs := race(ops...)
				require.NoError(t, errs[0], "unconditional commit")
				assert.LessOrEqual(t, succeeded(t, errs[1:]), 1, "conditional commits that succeeded")
				object, ok := latest(t, unconditional.Location())
				require.True(t, ok)
				assert.Equal(t, unconditional.StreamID, object.StreamID, "a conditional commit committed after the unconditional one")
			})

			run(t, "CommitObject IfNoneMatch against unconditional CommitObject and an upload"+suffix, func(t *testing.T) {
				// A new upload's pending object becomes the highest version between the commits'
				// precommit queries, so that they don't lock the same highest row.
				streams := pendings(t, metabasetest.RandObjectStream(), 2)
				unconditional, conditional := streams[0], streams[1]
				errs := make([]error, 2)
				var wg sync.WaitGroup
				wg.Go(func() { errs[0] = commit(unconditional, versioned, uuid.UUID{}, nil)() })
				// The unconditional commit waits after its precommit query by now.
				time.Sleep(3 * time.Millisecond)
				// The upload's version is far above the others, as a timestamp version would be,
				// so that it doesn't collide with the versions that the commits take.
				upload := conditional
				upload.Version += 1000
				pendings(t, upload, 1)
				wg.Go(func() { errs[1] = commit(conditional, versioned, uuid.UUID{}, []string{"*"})() })
				wg.Wait()

				require.NoError(t, errs[0], "unconditional commit")
				succeeded(t, errs[1:])
				objects, err := db.TestingAllObjects(ctx)
				require.NoError(t, err)
				var committed []uuid.UUID
				for _, object := range objects {
					if object.Location() == unconditional.Location() && object.Status != metabase.Pending {
						committed = append(committed, object.StreamID)
					}
				}
				// The conditional commit either came first, and the unconditional one replaced it
				// in an unversioned bucket, or failed.
				if versioned && errs[1] == nil {
					assert.ElementsMatch(t, []uuid.UUID{conditional.StreamID, unconditional.StreamID}, committed, "committed objects")
				} else {
					assert.Equal(t, []uuid.UUID{unconditional.StreamID}, committed, "committed objects")
				}
				// Either way, the unconditional commit is the latest.
				object, ok := latest(t, unconditional.Location())
				require.True(t, ok)
				assert.Equal(t, unconditional.StreamID, object.StreamID, "the conditional commit committed after the unconditional one")
			})
		}

		for _, tc := range bucketVersionings {
			suffix := " " + tc.name

			// Deletions also race in buckets with versioning suspended, where they replace the
			// object with a delete marker.

			run(t, "DeleteObjectLastCommitted IfMatchStreamID against CommitObject"+suffix, func(t *testing.T) {
				first := create(t, tc.versioned)
				ops := []func() error{func() error {
					_, err := db.DeleteObjectLastCommitted(ctx, metabase.DeleteObjectLastCommitted{
						ObjectLocation: first.Location(),
						Versioned:      tc.versioned,
						Suspended:      tc.suspended,
						IfMatch:        metabase.IfMatch{StreamID: first.StreamID},
					})
					return err
				}}
				for _, stream := range pendings(t, first.ObjectStream, racers-1) {
					ops = append(ops, commit(stream, tc.versioned, first.StreamID, nil))
				}
				exactlyOne(t, race(ops...))
			})

			// Conditional operations against unconditional ones: the result must be one that the
			// operations would have in some order, one at a time.

			run(t, "CommitObject IfMatchStreamID against unconditional DeleteObjectLastCommitted"+suffix, func(t *testing.T) {
				first := create(t, tc.versioned)
				ops := []func() error{func() error {
					_, err := db.DeleteObjectLastCommitted(ctx, metabase.DeleteObjectLastCommitted{
						ObjectLocation: first.Location(),
						Versioned:      tc.versioned,
						Suspended:      tc.suspended,
					})
					return err
				}}
				for _, stream := range pendings(t, first.ObjectStream, racers-1) {
					ops = append(ops, commit(stream, tc.versioned, first.StreamID, nil))
				}
				errs := race(ops...)
				require.NoError(t, errs[0], "unconditional deletion")
				assert.LessOrEqual(t, succeeded(t, errs[1:]), 1, "conditional commits that succeeded")
				// A conditional commit either came first, or failed, so the deletion is the last.
				_, ok := latest(t, first.Location())
				assert.False(t, ok, "a conditional commit committed after the deletion")
			})
		}

		run(t, "CommitObject IfMatchStreamID against DeleteObjectExactVersion unversioned", func(t *testing.T) {
			first := create(t, false)
			var removed int
			ops := []func() error{func() error {
				result, err := db.DeleteObjectExactVersion(ctx, metabase.DeleteObjectExactVersion{
					ObjectLocation: first.Location(),
					Version:        first.Version,
					StreamIDSuffix: first.StreamIDSuffix(),
				})
				removed = len(result.Removed)
				return err
			}}
			for _, stream := range pendings(t, first.ObjectStream, racers-1) {
				ops = append(ops, commit(stream, false, first.StreamID, nil))
			}
			errs := race(ops...)
			require.NoError(t, errs[0], "deletion")
			n := succeeded(t, errs[1:])
			assert.LessOrEqual(t, n, 1, "conditional commits that succeeded")
			// A conditional commit replaces the version, so the deletion either came first and
			// removed it, failing the commits, or came after one and removed nothing.
			if n == 1 {
				assert.Zero(t, removed, "objects that the deletion removed after a conditional commit")
			}
		})
	})
}

// TestCommitObjectSegmentDeleted checks that CommitObject doesn't commit an object with the wrong
// segment offsets when a segment that needs a new offset is deleted after the precommit query.
func TestCommitObjectSegmentDeleted(t *testing.T) {
	var config metainfo.Config
	cfgstruct.Bind(pflag.NewFlagSet("", pflag.PanicOnError), &config, cfgstruct.UseTestDefaults())

	// The databases run in parallel with one config, so each deletion is keyed by its stream ID.
	var deletes sync.Map
	metabasetest.RunWithConfig(t, metabase.Config{
		ApplicationName:  "satellite-metabase-test",
		MinPartSize:      config.MinPartSize,
		MaxNumberOfParts: config.MaxNumberOfParts,
		TestingAfterPrecommitQuery: func(stream metabase.ObjectStream) {
			if del, ok := deletes.LoadAndDelete(stream.StreamID); ok {
				del.(func())()
			}
		},
	}, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		obj := metabasetest.RandObjectStream()
		// The segments are at plain offset 0, so the second's offset changes at commit.
		metabasetest.CreatePendingObject(ctx, t, db, obj, 2)

		rawDB := db.ChooseAdapter(obj.ProjectID).(interface{ UnderlyingDB() tagsql.DB }).UnderlyingDB()
		query := `DELETE FROM segments WHERE stream_id = $1 AND position = $2`
		if rawDB.Name() == tagsql.TiDBName {
			query = `DELETE FROM segments WHERE stream_id = ? AND position = ?`
		}
		deletes.Store(obj.StreamID, func() {
			_, err := rawDB.ExecContext(ctx, query, obj.StreamID, int64(metabase.SegmentPosition{Index: 1}.Encode()))
			require.NoError(t, err)
		})

		_, err := db.CommitObject(ctx, metabase.CommitObject{ObjectStream: obj})

		objects, listErr := db.TestingAllObjects(ctx)
		require.NoError(t, listErr)
		require.Len(t, objects, 1)
		if rawDB.Name() == tagsql.CockroachName {
			// CockroachDB retries the transaction, which then commits the remaining segment.
			require.NoError(t, err)
			require.Equal(t, metabase.CommittedUnversioned, objects[0].Status)
			require.EqualValues(t, 1, objects[0].SegmentCount)
			return
		}

		var countErr *txutil.AffectedCountError
		require.ErrorAs(t, err, &countErr)
		require.Equal(t, txutil.AffectedCountError{Desc: "commit segment offsets update", Affected: 0, Expected: 1}, *countErr)
		require.Equal(t, metabase.Pending, objects[0].Status)
	})
}
