// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"storj.io/common/sync2"
	"storj.io/common/testcontext"
	"storj.io/common/testrand"
	"storj.io/storj/satellite/metabase"
	"storj.io/storj/satellite/metabase/metabasetest"
	"storj.io/storj/shared/dbutil"
	"storj.io/storj/shared/tagsql"
)

// inlineCommit returns the options to commit a versioned inline object to obj's location.
func inlineCommit(obj metabase.ObjectStream) metabase.CommitInlineObject {
	obj.StreamID = testrand.UUID()
	return metabase.CommitInlineObject{
		ObjectStream: obj,
		Encryption:   metabasetest.DefaultEncryption,
		Versioned:    true,
		CommitInlineSegment: metabase.CommitInlineSegment{
			ObjectStream:      obj,
			EncryptedKey:      testrand.Bytes(32),
			EncryptedKeyNonce: testrand.Bytes(32),
			PlainSize:         4,
			InlineData:        testrand.Bytes(4),
		},
	}
}

// TestVersionConflictConcurrency exercises the operations that compute the
// next object version. Two concurrent computations can pick the same version,
// and the losing write fails with a duplicate primary key error unless it is
// retried.
func TestVersionConflictConcurrency(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		if db.Implementation() == dbutil.Cockroach {
			t.Skip("CockroachDB's transactions are serializable, and this much contention exceeds their retries")
		}

		const workers = 8

		concurrently := func(t *testing.T, iterations int, fn func(worker, iteration int) error) {
			var group errgroup.Group
			for w := range workers {
				group.Go(func() error {
					for i := range iterations {
						if err := fn(w, i); err != nil {
							return err
						}
					}
					return nil
				})
			}
			require.NoError(t, group.Wait())
		}

		t.Run("BeginObjectNextVersion", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			obj := metabasetest.RandObjectStream()
			concurrently(t, 5, func(int, int) error {
				stream := obj
				stream.Version = metabase.NextVersion
				stream.StreamID = testrand.UUID()
				_, err := db.BeginObjectNextVersion(ctx, metabase.BeginObjectNextVersion{
					ObjectStream: stream,
					Encryption:   metabasetest.DefaultEncryption,
				})
				return err
			})
		})

		t.Run("DeleteObjectLastCommittedVersioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			stream := metabasetest.RandObjectStream()
			location := stream.Location()
			concurrently(t, 5, func(int, int) error {
				_, err := db.DeleteObjectLastCommitted(ctx, metabase.DeleteObjectLastCommitted{
					ObjectLocation: location,
					Versioned:      true,
				})
				return err
			})
		})

		t.Run("CommitObjectUnversioned", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			obj := metabasetest.RandObjectStream()
			concurrently(t, 3, func(int, int) error {
				stream := obj
				stream.Version = metabase.NextVersion
				stream.StreamID = testrand.UUID()
				pending, err := db.BeginObjectNextVersion(ctx, metabase.BeginObjectNextVersion{
					ObjectStream: stream,
					Encryption:   metabasetest.DefaultEncryption,
				})
				if err != nil {
					return err
				}
				_, err = db.CommitObject(ctx, metabase.CommitObject{ObjectStream: pending.ObjectStream})
				return err
			})
			objects, err := db.TestingAllObjects(ctx)
			require.NoError(t, err)
			require.Len(t, objects, 1)
			require.Equal(t, metabase.CommittedUnversioned, objects[0].Status)
		})

		t.Run("CommitInlineObject", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			const iterations = 5
			obj := metabasetest.RandObjectStream()
			concurrently(t, iterations, func(int, int) error {
				_, err := db.CommitInlineObject(ctx, inlineCommit(obj))
				return err
			})
			objects, err := db.TestingAllObjects(ctx)
			require.NoError(t, err)
			require.Equal(t, workers*iterations, len(objects), "versions lost to concurrent commits")
		})

		t.Run("FinishCopyObject", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			source := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 0)
			target := metabasetest.RandObjectStream()
			concurrently(t, 3, func(int, int) error {
				_, err := db.FinishCopyObject(ctx, metabase.FinishCopyObject{
					ObjectStream:          source.ObjectStream,
					NewBucket:             target.BucketName,
					NewEncryptedObjectKey: target.ObjectKey,
					NewStreamID:           testrand.UUID(),
					NewVersioned:          true,
				})
				return err
			})
		})

		t.Run("FinishMoveObject", func(t *testing.T) {
			defer metabasetest.DeleteAll{}.Check(ctx, t, db)

			const iterations = 3
			target := metabasetest.RandObjectStream()
			var sources [workers][iterations]metabase.Object
			for w := range workers {
				for i := range iterations {
					source := metabasetest.RandObjectStream()
					source.ProjectID = target.ProjectID
					sources[w][i] = metabasetest.CreateObject(ctx, t, db, source, 0)
				}
			}
			concurrently(t, iterations, func(w, i int) error {
				return db.FinishMoveObject(ctx, metabase.FinishMoveObject{
					ObjectStream:          sources[w][i].ObjectStream,
					NewBucket:             target.BucketName,
					NewEncryptedObjectKey: target.ObjectKey,
					NewVersioned:          true,
				})
			})
		})
	})
}

// TestNextVersionRace checks that writes that insert an object at the location's next version
// succeed when a concurrent transaction takes that version first.
func TestNextVersionRace(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		if db.Implementation() != dbutil.Postgres {
			t.Skip("uses Postgres lock views, and TestVersionConflictConcurrency covers the other databases")
		}
		rawDB := db.ChooseAdapter(testrand.UUID()).(interface{ UnderlyingDB() tagsql.DB }).UnderlyingDB()

		// race runs write while a transaction holds an uncommitted object at the next version of
		// loc, so that write computes the same version, and commits the transaction once write
		// waits for it.
		race := func(t *testing.T, loc metabase.ObjectLocation, write func() error) {
			var writeErr error
			var written sync2.Fence
			wait := func() {}
			tx, err := rawDB.BeginTx(ctx, nil)
			require.NoError(t, err)
			// Roll back before waiting, since the write waits for the transaction.
			defer func() {
				_ = tx.Rollback()
				wait()
			}()

			var pid int
			require.NoError(t, tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
			held := testrand.UUID()
			_, err = tx.ExecContext(ctx, `
				INSERT INTO objects (project_id, bucket_name, object_key, version, stream_id)
				SELECT $1, $2, $3, coalesce(max(version), 0) + 1, $4
				FROM objects
				WHERE (project_id, bucket_name, object_key) = ($1, $2, $3)
			`, loc.ProjectID, loc.BucketName, loc.ObjectKey, held)
			require.NoError(t, err)

			wait = sync2.Go(func() {
				defer written.Release()
				writeErr = write()
			})
			for {
				var blocked bool
				require.NoError(t, rawDB.QueryRowContext(ctx, `
					SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1::INT4 = ANY(pg_blocking_pids(pid)))
				`, pid).Scan(&blocked))
				if blocked {
					break
				}
				if written.Released() {
					require.Fail(t, "the write didn't wait for the transaction", "write error: %v", writeErr)
				}
				require.True(t, sync2.Sleep(ctx, time.Millisecond))
			}
			require.NoError(t, tx.Commit())
			wait()
			require.NoError(t, writeErr)

			var survived bool
			require.NoError(t, rawDB.QueryRowContext(ctx, `
				SELECT EXISTS (SELECT FROM objects WHERE stream_id = $1)
			`, held).Scan(&survived))
			require.True(t, survived, "the write replaced the transaction's object")
		}

		t.Run("BeginObjectNextVersion", func(t *testing.T) {
			obj := metabasetest.RandObjectStream()
			race(t, obj.Location(), func() error {
				obj.Version = metabase.NextVersion
				_, err := db.BeginObjectNextVersion(ctx, metabase.BeginObjectNextVersion{
					ObjectStream: obj,
					Encryption:   metabasetest.DefaultEncryption,
				})
				return err
			})
		})

		t.Run("CommitObject", func(t *testing.T) {
			// The pending object isn't the highest version, so its commit moves it to the next one.
			pending := metabasetest.RandObjectStream()
			pending.Version = 1
			metabasetest.CreatePendingObject(ctx, t, db, pending, 0)
			other := pending
			other.Version = 2
			other.StreamID = testrand.UUID()
			metabasetest.CreateObjectVersioned(ctx, t, db, other, 0)

			race(t, pending.Location(), func() error {
				_, err := db.CommitObject(ctx, metabase.CommitObject{
					ObjectStream: pending,
					Versioned:    true,
				})
				return err
			})
		})

		t.Run("CommitInlineObject", func(t *testing.T) {
			obj := metabasetest.RandObjectStream()
			race(t, obj.Location(), func() error {
				_, err := db.CommitInlineObject(ctx, inlineCommit(obj))
				return err
			})
		})

		t.Run("DeleteObjectLastCommittedVersioned", func(t *testing.T) {
			obj := metabasetest.RandObjectStream()
			loc := obj.Location()
			race(t, loc, func() error {
				_, err := db.DeleteObjectLastCommitted(ctx, metabase.DeleteObjectLastCommitted{
					ObjectLocation: loc,
					Versioned:      true,
				})
				return err
			})
		})

		t.Run("DeleteObjectLastCommittedSuspended", func(t *testing.T) {
			obj := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 0)
			loc := obj.Location()
			race(t, loc, func() error {
				_, err := db.DeleteObjectLastCommitted(ctx, metabase.DeleteObjectLastCommitted{
					ObjectLocation: loc,
					Suspended:      true,
				})
				return err
			})
		})

		t.Run("FinishCopyObject", func(t *testing.T) {
			source := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 0)
			destination := metabase.ObjectLocation{
				ProjectID:  source.ProjectID,
				BucketName: source.BucketName,
				ObjectKey:  source.ObjectKey + "-copy",
			}
			race(t, destination, func() error {
				_, err := db.FinishCopyObject(ctx, metabase.FinishCopyObject{
					ObjectStream:          source.ObjectStream,
					NewBucket:             destination.BucketName,
					NewEncryptedObjectKey: destination.ObjectKey,
					NewStreamID:           testrand.UUID(),
					NewVersioned:          true,
				})
				return err
			})
		})

		t.Run("FinishMoveObject", func(t *testing.T) {
			source := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 0)
			destination := metabase.ObjectLocation{
				ProjectID:  source.ProjectID,
				BucketName: source.BucketName,
				ObjectKey:  source.ObjectKey + "-moved",
			}
			race(t, destination, func() error {
				return db.FinishMoveObject(ctx, metabase.FinishMoveObject{
					ObjectStream:          source.ObjectStream,
					NewBucket:             destination.BucketName,
					NewEncryptedObjectKey: destination.ObjectKey,
					NewVersioned:          true,
				})
			})
		})
	})
}

// TestFinishCopyObjectUnversionedConcurrentCopies reproduces two concurrent
// unversioned copies to the same location leaving two committed unversioned
// objects behind (the "multiple committed unversioned objects" error).
//
// On TiDB a copy used to insert its pending object in a separate statement
// with a positive version (highest+1):
//
//  1. Copy C1 inserts pending v1. Its commit transaction finds no committed
//     unversioned object and updates v1 to committed, but has not committed yet.
//  2. Copy C2 inserts pending v2. Its unversioned check looks only at committed
//     statuses, so it skips C1's still-pending v1 and does not wait for C1.
//     C2 commits v2, then C1 commits v1.
//
// Now the pending copy gets a negative version, so C1's v1 is C2's highest
// version and C2 waits for C1's lock.
//
// C1 is emulated with the old statements in a raw transaction, so the
// interleaving is deterministic. C2 is the real FinishCopyObject.
func TestFinishCopyObjectUnversionedConcurrentCopies(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		if db.Implementation() != dbutil.TiDB {
			t.Skip("TiDB only: pending copy objects get a positive version in a separate statement")
		}
		defer metabasetest.DeleteAll{}.Check(ctx, t, db)

		rawDB := db.ChooseAdapter(testrand.UUID()).(*metabase.TiDBAdapter).UnderlyingDB()

		// Test databases have a unique index that production does not have. It
		// turns this race into a duplicate key error and a retry, hiding it.
		_, err := rawDB.ExecContext(ctx, `ALTER TABLE objects DROP INDEX objects_one_unversioned_per_location`)
		require.NoError(t, err)

		source := metabasetest.CreateObject(ctx, t, db, metabasetest.RandObjectStream(), 0)

		target := metabasetest.RandObjectStream()
		target.ProjectID = source.ProjectID // a copy stays within the project
		target.Version = 1
		location := []any{target.ProjectID.Bytes(), target.BucketName, target.ObjectKey}

		// C1: pending copy object with a positive version, as the old insertPendingCopyObject inserted it.
		require.NoError(t, db.TestingBatchInsertObjects(ctx, []metabase.RawObject{{
			ObjectStream: target,
			CreatedAt:    time.Now(),
			Status:       metabase.Pending,
			Encryption:   metabasetest.DefaultEncryption,
		}}))

		// C1: commit transaction up to, but not including, COMMIT.
		conn, err := rawDB.Conn(ctx)
		require.NoError(t, err)
		defer ctx.Check(conn.Close)

		c1, err := conn.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = c1.Rollback() }()

		var highest int64
		require.NoError(t, c1.QueryRowContext(ctx, `
			SELECT version FROM objects
			WHERE (project_id, bucket_name, object_key) = (?, ?, ?) AND version > 0
			ORDER BY version DESC LIMIT 1
			FOR UPDATE`, location...).Scan(&highest))
		require.EqualValues(t, 1, highest)

		var unversionedCount int
		require.NoError(t, c1.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM (
				SELECT version FROM objects
				WHERE (project_id, bucket_name, object_key) = (?, ?, ?) AND version > 0
					AND status IN (3, 6)
				FOR UPDATE
			) AS unversioned`, location...).Scan(&unversionedCount))
		require.Zero(t, unversionedCount)

		_, err = c1.ExecContext(ctx, `
			UPDATE objects SET status = ?, zombie_deletion_deadline = NULL
			WHERE (project_id, bucket_name, object_key, version) = (?, ?, ?, ?)
				AND status = ?`,
			append([]any{metabase.CommittedUnversioned}, append(location, target.Version, metabase.Pending)...)...)
		require.NoError(t, err)

		// C2: a second unversioned copy to the same location.
		c2Done := make(chan error, 1)
		go func() {
			c2Ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			_, err := db.FinishCopyObject(c2Ctx, metabase.FinishCopyObject{
				ObjectStream:          source.ObjectStream,
				NewBucket:             target.BucketName,
				NewEncryptedObjectKey: target.ObjectKey,
				NewStreamID:           testrand.UUID(),
				NewVersioned:          false,
			})
			c2Done <- err
		}()

		// Commit C1 once C2 has finished (the bug) or is waiting for C1's locks
		// (a correct implementation).
		var c2Err error
		c2Finished := false
		require.Eventually(t, func() bool {
			select {
			case c2Err = <-c2Done:
				c2Finished = true
				return true
			default:
			}
			var waits int
			err := rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.data_lock_waits`).Scan(&waits)
			return err == nil && waits > 0
		}, 30*time.Second, 10*time.Millisecond, "C2 neither finished nor waited for C1")

		require.NoError(t, c1.Commit())
		if !c2Finished {
			c2Err = <-c2Done
		}
		require.NoError(t, c2Err)

		objects, err := db.TestingAllObjects(ctx)
		require.NoError(t, err)

		var unversioned []metabase.Object
		for _, object := range objects {
			if object.Location() != target.Location() {
				continue
			}
			if object.Status == metabase.CommittedUnversioned || object.Status == metabase.DeleteMarkerUnversioned {
				unversioned = append(unversioned, object)
			}
		}
		require.Len(t, unversioned, 1, "expected exactly one committed unversioned object, got: %+v", unversioned)
	}, metabasetest.WithTimestampVersioning)
}
