// Copyright (C) 2021 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase_test

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"storj.io/common/storj"
	"storj.io/common/testcontext"
	"storj.io/common/testrand"
	"storj.io/common/uuid"
	"storj.io/storj/satellite/metabase"
	"storj.io/storj/satellite/metabase/metabasetest"
	"storj.io/storj/shared/dbutil"
	"storj.io/storj/shared/tagsql"
)

func TestColdAliasReadsWithOneConnection(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		obj := metabasetest.RandObjectStream()
		metabasetest.CreateObject(ctx, t, db, obj, 3)
		adapter := db.ChooseAdapter(obj.ProjectID)
		pool := adapter.(interface{ UnderlyingDB() tagsql.DB }).UnderlyingDB()
		defer pool.SetMaxOpenConns(pool.Stats().MaxOpenConnections)
		pool.SetMaxOpenConns(1)
		expected := metabase.Pieces{{Number: 0, StorageNode: storj.NodeID{2}}}

		t.Run("list", func(t *testing.T) {
			bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			cache := metabase.NewNodeAliasCache(db, false)
			page, err := adapter.ListSegments(bounded, metabase.ListSegments{
				ProjectID: obj.ProjectID,
				StreamID:  obj.StreamID,
				Limit:     2,
			}, cache)
			require.NoError(t, err)
			require.Len(t, page.Segments, 2)
			require.True(t, page.More)
			for _, segment := range page.Segments {
				require.Equal(t, expected, segment.Pieces)
			}
		})

		t.Run("loop", func(t *testing.T) {
			bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			cache := metabase.NewNodeAliasCache(db, false)
			var indices []uint32
			err := adapter.IterateLoopSegments(bounded, cache, metabase.IterateLoopSegments{BatchSize: 2}, func(ctx context.Context, it metabase.LoopSegmentsIterator) error {
				var item metabase.LoopSegmentEntry
				for it.Next(ctx, &item) {
					require.Equal(t, expected, item.Pieces)
					indices = append(indices, item.Position.Index)
				}
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, []uint32{0, 1, 2}, indices)
		})
	})
}

// loopSnapshotTime waits for the test data to be visible in a historical
// read. Under concurrent schema changes TiDB can lose access to the
// temporary database at older timestamps. Use a recent, verified timestamp
// and retry only the setup query. The loop itself must succeed immediately.
func loopSnapshotTime(ctx context.Context, t *testing.T, db *metabase.DB, wantSegments int) time.Time {
	t.Helper()
	raw := db.ChooseAdapter(uuid.UUID{}).(interface{ UnderlyingDB() tagsql.DB }).UnderlyingDB()
	impl := db.Implementation()
	const lag = 100 * time.Millisecond
	var snapshot time.Time
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		now, err := db.Now(ctx)
		require.NoError(c, err)
		snapshot = now.Add(-lag)
		var count int
		err = raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM segments"+impl.AsOfSystemTime(snapshot)).Scan(&count)
		require.NoError(c, err)
		require.Equal(c, wantSegments, count)
	}, 10*time.Second, lag)
	return snapshot
}

func TestIterateLoopSegments(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		t.Run("Limit is negative", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)
			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					BatchSize: -1,
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "BatchSize is negative",
			}.Check(ctx, t, db)
			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("Limit is too large", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)
			// rejected rather than clamped, so that a caller grouping the entries it
			// receives by the size it asked for cannot end up with a group spanning
			// two pages, whose earlier entries the iterator has already overwritten
			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					BatchSize: 50001,
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "BatchSize is too large, maximum is 50000",
			}.Check(ctx, t, db)
			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("Wrongly defined ranges", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			startStreamID, err := uuid.New()
			require.NoError(t, err)

			endStreamID, err := uuid.New()
			require.NoError(t, err)

			if startStreamID.Less(endStreamID) {
				startStreamID, endStreamID = endStreamID, startStreamID
			}

			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					StartStreamID: startStreamID,
					EndStreamID:   endStreamID,
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "EndStreamID is smaller than StartStreamID",
			}.Check(ctx, t, db)

			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					StartStreamID: startStreamID,
					EndStreamID:   startStreamID,
				},
				ErrClass: &metabase.ErrInvalidRequest,
				ErrText:  "StartStreamID and EndStreamID must be different",
			}.Check(ctx, t, db)
			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					StartStreamID: startStreamID,
				},
				Result: nil,
			}.Check(ctx, t, db)

			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("no segments", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					BatchSize: 0,
				},
				Result: nil,
			}.Check(ctx, t, db)

			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					BatchSize: 10,
				},
				Result: nil,
			}.Check(ctx, t, db)

			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					BatchSize: 10,
				},
				Result: nil,
			}.Check(ctx, t, db)

			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					BatchSize: 10,
				},
				Result: nil,
			}.Check(ctx, t, db)

			startStreamID, err := uuid.New()
			require.NoError(t, err)

			endStreamID, err := uuid.New()
			require.NoError(t, err)

			if endStreamID.Less(startStreamID) {
				startStreamID, endStreamID = endStreamID, startStreamID
			}

			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					BatchSize:     10,
					StartStreamID: startStreamID,
					EndStreamID:   endStreamID,
				},
				Result: nil,
			}.Check(ctx, t, db)

			metabasetest.Verify{}.Check(ctx, t, db)
		})

		t.Run("segments from pending and committed objects", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			now := time.Now()

			pending := metabasetest.RandObjectStream()
			metabasetest.CreatePendingObject(ctx, t, db, pending, 2)

			committed := metabasetest.RandObjectStream()
			metabasetest.CreateObject(ctx, t, db, committed, 3)

			expectedExpiresAt := now.Add(33 * time.Hour)
			committedExpires := metabasetest.RandObjectStream()
			metabasetest.CreateExpiredObject(ctx, t, db, committedExpires, 1, expectedExpiresAt)

			genericLoopEntry := metabase.LoopSegmentEntry{
				RootPieceID:   storj.PieceID{1},
				Pieces:        metabase.Pieces{{Number: 0, StorageNode: storj.NodeID{2}}},
				CreatedAt:     now,
				EncryptedSize: 1024,
				PlainSize:     512,
				PlainOffset:   0,
				Redundancy:    metabasetest.DefaultRedundancy,
			}

			expectedSource := db.ChooseAdapter(committed.ProjectID).Name()

			expected := []metabase.LoopSegmentEntry{}
			for _, expect := range []struct {
				StreamID    uuid.UUID
				Position    metabase.SegmentPosition
				PlainOffset int64
				ExpiresAt   *time.Time
			}{
				{pending.StreamID, metabase.SegmentPosition{0, 0}, 0, nil},
				{pending.StreamID, metabase.SegmentPosition{0, 1}, 0, nil},
				{committed.StreamID, metabase.SegmentPosition{0, 0}, 0, nil},
				{committed.StreamID, metabase.SegmentPosition{0, 1}, 512, nil},
				{committed.StreamID, metabase.SegmentPosition{0, 2}, 1024, nil},
				{committedExpires.StreamID, metabase.SegmentPosition{0, 0}, 0, &expectedExpiresAt},
			} {
				entry := genericLoopEntry
				entry.StreamID = expect.StreamID
				entry.Position = expect.Position
				entry.PlainOffset = expect.PlainOffset
				entry.ExpiresAt = expect.ExpiresAt
				entry.AliasPieces = metabase.AliasPieces([]metabase.AliasPiece{
					{Alias: 1},
				})
				entry.Source = expectedSource
				expected = append(expected, entry)
			}

			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					BatchSize: 1,
				},
				Result: expected,
			}.Check(ctx, t, db)

			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					BatchSize: 1,
				},
				Result: expected,
			}.Check(ctx, t, db)
		})

		t.Run("streamID range", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			now := time.Now()

			numberOfObjects := 10
			numberOfSegmentsPerObject := 3

			expected := make([]metabase.LoopSegmentEntry, numberOfObjects*numberOfSegmentsPerObject)
			expectedRaw := make([]metabase.RawSegment, numberOfObjects*numberOfSegmentsPerObject)
			expectedObjects := make([]metabase.RawObject, numberOfObjects)

			for i := 0; i < numberOfObjects; i++ {
				committed := metabasetest.RandObjectStream()

				source := db.ChooseAdapter(committed.ProjectID).Name()

				expectedObjects[i] = metabase.RawObject(
					metabasetest.CreateObject(ctx, t, db, committed, byte(numberOfSegmentsPerObject)))

				for j := 0; j < numberOfSegmentsPerObject; j++ {

					entry := metabase.LoopSegmentEntry{
						StreamID:      committed.StreamID,
						Position:      metabase.SegmentPosition{0, uint32(j)},
						RootPieceID:   storj.PieceID{1},
						Pieces:        metabase.Pieces{{Number: 0, StorageNode: storj.NodeID{2}}},
						CreatedAt:     now,
						EncryptedSize: 1024,
						PlainSize:     512,
						PlainOffset:   int64(j) * 512,
						Redundancy:    metabasetest.DefaultRedundancy,
						AliasPieces: metabase.AliasPieces([]metabase.AliasPiece{
							{Alias: 1},
						}),
						Source: source,
					}
					expected[i*numberOfSegmentsPerObject+j] = entry
					expectedRaw[i*numberOfSegmentsPerObject+j] = metabase.RawSegment{
						StreamID:      entry.StreamID,
						Position:      entry.Position,
						RootPieceID:   entry.RootPieceID,
						Pieces:        entry.Pieces,
						CreatedAt:     entry.CreatedAt,
						EncryptedSize: entry.EncryptedSize,
						PlainSize:     entry.PlainSize,
						PlainOffset:   entry.PlainOffset,
						Redundancy:    entry.Redundancy,

						EncryptedKey:      []byte{3},
						EncryptedKeyNonce: []byte{4},
						EncryptedETag:     []byte{5},
						EncryptedChecksum: []byte{6},
					}
				}
			}
			sort.Slice(expected, func(i, j int) bool {
				if expected[i].StreamID.Less(expected[j].StreamID) {
					return true
				}
				if expected[i].StreamID == expected[j].StreamID {
					return expected[i].Position.Less(expected[j].Position)
				}
				return false
			})

			sort.Slice(expectedObjects, func(i, j int) bool {
				return expectedObjects[i].StreamID.Less(expectedObjects[j].StreamID)
			})

			{ // StartStreamID set
				metabasetest.IterateLoopSegments{
					Opts: metabase.IterateLoopSegments{
						StartStreamID: expectedObjects[0].StreamID,
					},
					Result: expected[numberOfSegmentsPerObject:],
				}.Check(ctx, t, db)

				metabasetest.IterateLoopSegments{
					Opts: metabase.IterateLoopSegments{
						StartStreamID: expectedObjects[0].StreamID,
						BatchSize:     1,
					},
					Result: expected[numberOfSegmentsPerObject:],
				}.Check(ctx, t, db)
			}

			{ // EndStreamID set
				metabasetest.IterateLoopSegments{
					Opts: metabase.IterateLoopSegments{
						EndStreamID: expectedObjects[3].StreamID,
					},
					Result: expected[:4*numberOfSegmentsPerObject],
				}.Check(ctx, t, db)

				metabasetest.IterateLoopSegments{
					Opts: metabase.IterateLoopSegments{
						BatchSize:   1,
						EndStreamID: expectedObjects[3].StreamID,
					},
					Result: expected[:4*numberOfSegmentsPerObject],
				}.Check(ctx, t, db)

				metabasetest.IterateLoopSegments{
					Opts: metabase.IterateLoopSegments{
						BatchSize:   1,
						EndStreamID: expectedObjects[numberOfObjects-1].StreamID,
					},
					Result: expected,
				}.Check(ctx, t, db)
			}

			{ // StartStreamID and EndStreamID set
				metabasetest.IterateLoopSegments{
					Opts: metabase.IterateLoopSegments{
						StartStreamID: expectedObjects[0].StreamID,
						EndStreamID:   expectedObjects[5].StreamID,
					},
					Result: expected[numberOfSegmentsPerObject : 6*numberOfSegmentsPerObject],
				}.Check(ctx, t, db)

				metabasetest.IterateLoopSegments{
					Opts: metabase.IterateLoopSegments{
						BatchSize:     1,
						StartStreamID: expectedObjects[0].StreamID,
						EndStreamID:   expectedObjects[5].StreamID,
					},
					Result: expected[numberOfSegmentsPerObject : 6*numberOfSegmentsPerObject],
				}.Check(ctx, t, db)
			}

			metabasetest.Verify{
				Objects:  expectedObjects,
				Segments: expectedRaw,
			}.Check(ctx, t, db)
		})

		t.Run("check segment source", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			object := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 1)
			expectedSource := db.ChooseAdapter(object.ProjectID).Name()

			err := db.IterateLoopSegments(ctx, metabase.IterateLoopSegments{
				BatchSize: 1,
			}, func(ctx context.Context, lsi metabase.LoopSegmentsIterator) error {

				var entry metabase.LoopSegmentEntry
				for lsi.Next(ctx, &entry) {
					require.Equal(t, expectedSource, entry.Source)
				}
				return nil
			})
			require.NoError(t, err)
		})

		t.Run("entries of a batch do not share AliasPieces", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			// AliasPieces.SetBytes reuses the backing array, so an iterator scanning
			// every row into one entry used to hand out entries that all pointed at the
			// last row's aliases. Consumers (the ranged loop's provider) collect a whole
			// batch before processing it, so each entry must own its aliases.
			const numberOfSegments = 5

			obj := metabasetest.RandObjectStream()
			metabasetest.CreateTestObject{
				// give every segment its own storage node, hence its own alias
				CreateSegment: func(object metabase.Object, index int) metabase.Segment {
					pieces := metabase.Pieces{{Number: 0, StorageNode: testrand.NodeID()}}
					position := metabase.SegmentPosition{Part: 0, Index: uint32(index)}

					metabasetest.BeginSegment{
						Opts: metabase.BeginSegment{
							ObjectStream:        object.ObjectStream,
							Position:            position,
							RootPieceID:         storj.PieceID{byte(index + 1)},
							Pieces:              pieces,
							ObjectExistsChecked: true,
						},
					}.Check(ctx, t, db)

					metabasetest.CommitSegment{
						Opts: metabase.CommitSegment{
							ObjectStream:      object.ObjectStream,
							Position:          position,
							RootPieceID:       storj.PieceID{1},
							Pieces:            pieces,
							EncryptedKey:      []byte{3},
							EncryptedKeyNonce: []byte{4},
							EncryptedETag:     []byte{5},
							EncryptedChecksum: []byte{6},
							EncryptedSize:     1024,
							PlainSize:         512,
							PlainOffset:       int64(index) * 512,
							Redundancy:        metabasetest.DefaultRedundancy,
						},
					}.Check(ctx, t, db)

					return metabase.Segment{}
				},
			}.Run(ctx, t, db, obj, numberOfSegments)

			var entries []metabase.LoopSegmentEntry
			err := db.IterateLoopSegments(ctx, metabase.IterateLoopSegments{
				BatchSize: numberOfSegments,
			}, func(ctx context.Context, lsi metabase.LoopSegmentsIterator) error {
				var entry metabase.LoopSegmentEntry
				for lsi.Next(ctx, &entry) {
					entries = append(entries, entry)
				}
				return nil
			})
			require.NoError(t, err)
			require.Len(t, entries, numberOfSegments)

			aliasMap, err := db.LatestNodesAliasMap(ctx)
			require.NoError(t, err)

			seen := map[metabase.NodeAlias]bool{}
			for _, entry := range entries {
				require.Len(t, entry.AliasPieces, 1)
				alias := entry.AliasPieces[0].Alias
				require.False(t, seen[alias], "AliasPieces are shared between entries of a batch")
				seen[alias] = true

				// and they must still describe the same node as the converted pieces
				require.Len(t, entry.Pieces, 1)
				id, ok := aliasMap.Node(alias)
				require.True(t, ok)
				require.Equal(t, entry.Pieces[0].StorageNode, id)
			}
		})

		t.Run("batch size", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			segments := []metabase.RawSegment{}
			expectedSegments := []metabase.LoopSegmentEntry{}
			expectedSource := db.ChooseAdapter(uuid.UUID{}).Name()
			for i := 0; i < 10; i++ {
				segment := metabasetest.DefaultRawSegment(metabasetest.RandObjectStream(), metabase.SegmentPosition{})
				segments = append(segments, segment)
				expectedSegments = append(expectedSegments, metabase.LoopSegmentEntry{
					StreamID:      segment.StreamID,
					Position:      segment.Position,
					CreatedAt:     segment.CreatedAt,
					ExpiresAt:     segment.ExpiresAt,
					RepairedAt:    segment.RepairedAt,
					RootPieceID:   segment.RootPieceID,
					EncryptedSize: segment.EncryptedSize,
					PlainOffset:   segment.PlainOffset,
					PlainSize:     segment.PlainSize,
					Pieces:        segment.Pieces,
					Redundancy:    segment.Redundancy,
					Placement:     segment.Placement,
					Source:        expectedSource,
				})
			}

			err := db.TestingBatchInsertSegments(ctx, segments)
			require.NoError(t, err)

			for _, batchSize := range []int{0, 1, 2, 3, 8, 9, 2000} {
				metabasetest.IterateLoopSegments{
					Opts: metabase.IterateLoopSegments{
						BatchSize: batchSize,
					},
					Result: expectedSegments,
				}.Check(ctx, t, db)
			}
		})

		t.Run("fixed read timestamp", func(t *testing.T) {
			impl := db.Implementation()
			supported := impl == dbutil.Cockroach || impl == dbutil.TiDB
			if !supported {
				// backends without fixed-timestamp reads must refuse instead
				// of silently falling back to live reads
				metabasetest.IterateLoopSegments{
					Opts: metabase.IterateLoopSegments{
						BatchSize:     1,
						ReadTimestamp: time.Now(),
					},
					ErrClass: &metabase.ErrInvalidRequest,
					ErrText:  "/ReadTimestamp is not supported/",
				}.Check(ctx, t, db)

				// unless the caller allows live reads, for testing and
				// restored backups
				defer metabasetest.DeleteAll{}.Check(ctx, t, db)

				segment := metabasetest.DefaultRawSegment(metabasetest.RandObjectStream(), metabase.SegmentPosition{})
				require.NoError(t, db.TestingBatchInsertSegments(ctx, []metabase.RawSegment{segment}))

				metabasetest.IterateLoopSegments{
					Opts: metabase.IterateLoopSegments{
						BatchSize:      1,
						ReadTimestamp:  time.Now(),
						AllowLiveReads: true,
					},
					Result: []metabase.LoopSegmentEntry{{
						StreamID:      segment.StreamID,
						Position:      segment.Position,
						CreatedAt:     segment.CreatedAt,
						ExpiresAt:     segment.ExpiresAt,
						RepairedAt:    segment.RepairedAt,
						RootPieceID:   segment.RootPieceID,
						EncryptedSize: segment.EncryptedSize,
						PlainOffset:   segment.PlainOffset,
						PlainSize:     segment.PlainSize,
						Pieces:        segment.Pieces,
						Redundancy:    segment.Redundancy,
						Placement:     segment.Placement,
						Source:        db.ChooseAdapter(uuid.UUID{}).Name(),
					}},
				}.Check(ctx, t, db)
				return
			}

			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			beforeUpload := loopSnapshotTime(ctx, t, db, 0)
			object := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 1)

			// reading before the object was committed must not see it
			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					BatchSize:     1,
					ReadTimestamp: beforeUpload,
				},
				Result: nil,
			}.Check(ctx, t, db)

			// reading after the object was committed must see it
			afterUpload := loopSnapshotTime(ctx, t, db, 1)
			defaultSegment := metabasetest.DefaultRawSegment(object.ObjectStream, metabase.SegmentPosition{})
			metabasetest.IterateLoopSegments{
				Opts: metabase.IterateLoopSegments{
					BatchSize:     1,
					ReadTimestamp: afterUpload,
				},
				Result: []metabase.LoopSegmentEntry{
					{
						StreamID:      object.StreamID,
						CreatedAt:     beforeUpload,
						EncryptedSize: defaultSegment.EncryptedSize,
						PlainSize:     defaultSegment.PlainSize,
						RootPieceID:   defaultSegment.RootPieceID,
						Redundancy:    defaultSegment.Redundancy,
						Pieces:        defaultSegment.Pieces,
						Source:        db.ChooseAdapter(object.ProjectID).Name(),
					},
				},
			}.Check(ctx, t, db)
		})

		t.Run("consistent snapshot across concurrent copy", func(t *testing.T) {
			// This is the property the gc-bf safepoint exists for: a server-side
			// copy interleaved with the bloom-filter scan must not hide a live
			// piece. A copy relocates a piece reference to a new segment (same
			// RootPieceID/pieces as the original); if that copy sorts before the
			// loop cursor while the original is deleted, a live read of the next
			// batch sees neither, and GC would drop still-referenced pieces. A
			// pinned ReadTimestamp reads one snapshot across all batches, so the
			// original stays visible and its pieces are retained.
			impl := db.Implementation()
			if impl != dbutil.Cockroach && impl != dbutil.TiDB {
				t.Skip("requires fixed-timestamp reads")
			}

			// StreamID controls scan order (ORDER BY stream_id ASC). The filler
			// sorts first so the cursor advances past it before we mutate, while
			// the original is still ahead; the copy sorts before the cursor so a
			// non-snapshot read of the next batch skips it.
			newStream := func(first byte, key string) metabase.ObjectStream {
				s := metabasetest.RandObjectStream()
				s.ObjectKey = metabase.ObjectKey(key)
				s.StreamID = uuid.UUID{first}
				return s
			}
			copyStreamFor := func(o metabase.Object, first byte, key string) metabase.ObjectStream {
				s := o.ObjectStream
				s.ObjectKey = metabase.ObjectKey(key)
				s.StreamID = uuid.UUID{first}
				return s
			}

			// scanWithCopy runs a BatchSize=1 loop and, right after the first
			// segment, server-side copies original to copyStream and deletes the
			// original, then reports the stream IDs the scan observed.
			scanWithCopy := func(readTS time.Time, original metabase.Object, copyStream metabase.ObjectStream) []uuid.UUID {
				var seen []uuid.UUID
				injected := false
				err := db.IterateLoopSegments(ctx, metabase.IterateLoopSegments{
					BatchSize:     1,
					ReadTimestamp: readTS,
				}, func(iterCtx context.Context, it metabase.LoopSegmentsIterator) error {
					var item metabase.LoopSegmentEntry
					for it.Next(iterCtx, &item) {
						seen = append(seen, item.StreamID)
						if injected {
							continue
						}
						injected = true
						metabasetest.CreateObjectCopy{
							OriginalObject:   original,
							CopyObjectStream: &copyStream,
						}.Run(ctx, t, db)
						_, err := db.DeleteObjectExactVersion(iterCtx, metabase.DeleteObjectExactVersion{
							ObjectLocation: original.Location(),
							Version:        original.Version,
						})
						require.NoError(t, err)
					}
					return nil
				})
				require.NoError(t, err)
				return seen
			}

			// Pinned: the snapshot hides the mid-scan copy+delete, so the
			// original (and its still-live pieces) stays visible to the scan.
			metabasetest.DeleteAll{}.Check(ctx, t, db)
			metabasetest.CreateObject(ctx, t, db, newStream(0x40, "filler"), 1)
			original := metabasetest.CreateObject(ctx, t, db, newStream(0x80, "original"), 1)
			readTS := loopSnapshotTime(ctx, t, db, 2)

			seen := scanWithCopy(readTS, original, copyStreamFor(original, 0x10, "copy-pinned"))
			require.Contains(t, seen, original.StreamID,
				"pinned scan must still see the original's live pieces despite the concurrent copy+delete")

			// Control: without a pinned snapshot the same interleaving hides the
			// piece — the original is gone and the copy sorts before the cursor,
			// so the next batch sees neither. This is the data loss the safepoint
			// prevents; asserting it proves the test above is not vacuous.
			metabasetest.DeleteAll{}.Check(ctx, t, db)
			metabasetest.CreateObject(ctx, t, db, newStream(0x40, "filler"), 1)
			original = metabasetest.CreateObject(ctx, t, db, newStream(0x80, "original"), 1)
			copyStream := copyStreamFor(original, 0x10, "copy-live")

			seen = scanWithCopy(time.Time{}, original, copyStream)
			require.NotContains(t, seen, original.StreamID, "control: original should be deleted")
			require.NotContains(t, seen, copyStream.StreamID,
				"control: a live read misses the piece the safepoint is designed to retain")
		})
	})
}
