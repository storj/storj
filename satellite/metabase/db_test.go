// Copyright (C) 2021 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"storj.io/common/testcontext"
	"storj.io/common/testrand"
	"storj.io/storj/satellite/metabase"
	"storj.io/storj/satellite/metabase/metabasetest"
	"storj.io/storj/shared/dbutil/dbtest"
	"storj.io/storj/shared/dbutil/pgutil/pgerrcode"
	"storj.io/storj/shared/dbutil/tidbutil"
)

func TestOpenDatabaseWithMigrationClosesOnFailure(t *testing.T) {
	var opened metabase.Adapter
	db, err := metabase.OpenDatabaseWithMigration(t.Context(), zap.NewNop(), metabase.DatabaseConfig{
		URL:             dbtest.PickPostgres(t),
		MigrationUnsafe: "unknown",
		Config: metabase.Config{
			ApplicationName: "satellite-metabase-test",
			TestingWrapAdapter: func(adapter metabase.Adapter) metabase.Adapter {
				opened = adapter
				return adapter
			},
		},
	})
	require.ErrorContains(t, err, "unsupported migration type")
	require.Nil(t, db)
	require.NotNil(t, opened)
	require.ErrorContains(t, opened.Ping(t.Context()), "closed")
}

func TestNow(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		sysnow := time.Now()
		now, err := db.Now(ctx)
		require.NoError(t, err)
		require.WithinDuration(t, sysnow, now, 5*time.Second)
	})
}

func TestFullMigration(t *testing.T) {
	migration := func(ctx context.Context, db *metabase.DB) error {
		return db.MigrateToLatest(ctx)
	}

	metabasetest.RunWithMigration(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		sysnow := time.Now()
		now, err := db.Now(ctx)
		require.NoError(t, err)
		require.WithinDuration(t, sysnow, now, 5*time.Second)
	}, migration)
}

func TestUnversionedLocationsWithSameConcatenation(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		first, second := metabasetest.RandObjectStream(), metabasetest.RandObjectStream()
		second.ProjectID = first.ProjectID
		first.BucketName, first.ObjectKey = "abc", "def"
		second.BucketName, second.ObjectKey = "abcd", "ef"
		metabasetest.CreateObject(ctx, t, db, first, 0)
		metabasetest.CreateObject(ctx, t, db, second, 0)
	})
}

func TestDisallowDoubleUnversioned(t *testing.T) {
	metabasetest.Run(t, func(ctx *testcontext.Context, t *testing.T, db *metabase.DB) {
		// This checks that TestingUniqueUnversioned=true indeed works as needed.
		objStream := metabasetest.RandObjectStream()
		obj := metabasetest.CreateObject(ctx, t, db, objStream, 0)

		object := metabase.RawObject{
			ObjectStream: metabase.ObjectStream{
				ProjectID:  obj.ProjectID,
				BucketName: obj.BucketName,
				ObjectKey:  obj.ObjectKey,
				Version:    obj.Version + 1,
				StreamID:   testrand.UUID(),
			},
			Status: metabase.CommittedUnversioned,
		}

		err := db.TestingBatchInsertObjects(ctx, []metabase.RawObject{object})

		require.True(t, pgerrcode.IsConstraintViolation(err) || tidbutil.IsConstraintViolation(err))
		require.ErrorContains(t, err, "objects_one_unversioned_per_location")

		object.Status = metabase.DeleteMarkerUnversioned
		err = db.TestingBatchInsertObjects(ctx, []metabase.RawObject{object})

		require.True(t, pgerrcode.IsConstraintViolation(err) || tidbutil.IsConstraintViolation(err))
		require.ErrorContains(t, err, "objects_one_unversioned_per_location")

		metabasetest.Verify{
			Objects: []metabase.RawObject{
				metabase.RawObject(obj),
			},
		}.Check(ctx, t, db)
	})
}
