// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package metainfo_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"storj.io/common/pb"
	"storj.io/common/rpc/rpcstatus"
	"storj.io/common/rpc/rpctest"
	"storj.io/common/testcontext"
	"storj.io/common/testrand"
	"storj.io/storj/private/testplanet"
)

func TestEndpoint_ReportMissingBucket(t *testing.T) {
	testplanet.Run(t, testplanet.Config{
		SatelliteCount: 1,
		UplinkCount:    1,
	}, func(t *testing.T, ctx *testcontext.Context, planet *testplanet.Planet) {
		satellite := planet.Satellites[0]
		apiKey := planet.Uplinks[0].APIKey[satellite.ID()]
		endpoint := satellite.Metainfo.Endpoint
		header := &pb.RequestHeader{ApiKey: apiKey.SerializeRaw()}

		bucket := testrand.BucketName()
		require.NoError(t, planet.Uplinks[0].TestingCreateBucket(ctx, satellite, bucket))
		missingBucket := testrand.BucketName()
		key := []byte(testrand.Path())

		type request struct {
			name string
			call func(bucket string, report bool) error
		}
		for _, req := range []request{
			{name: "GetObject", call: func(bucket string, report bool) error {
				_, err := endpoint.GetObject(ctx, &pb.GetObjectRequest{
					Header:              header,
					Bucket:              []byte(bucket),
					EncryptedObjectKey:  key,
					ReportMissingBucket: report,
				})
				return err
			}},
			{name: "DownloadObject", call: func(bucket string, report bool) error {
				// DownloadObject needs the peer's identity, so it's called over RPC.
				conn, err := planet.Uplinks[0].Dialer.DialNodeURL(ctx, satellite.NodeURL())
				require.NoError(t, err)
				defer ctx.Check(conn.Close)

				_, err = pb.NewDRPCMetainfoClient(conn).DownloadObject(ctx, &pb.DownloadObjectRequest{
					Header:              header,
					Bucket:              []byte(bucket),
					EncryptedObjectKey:  key,
					ReportMissingBucket: report,
				})
				return err
			}},
		} {
			t.Run(req.name, func(t *testing.T) {
				// Clients that don't ask get a missing object, as before.
				rpctest.RequireStatusContains(t, req.call(missingBucket, false), rpcstatus.NotFound, "object not found")

				rpctest.RequireStatusContains(t, req.call(missingBucket, true), rpcstatus.BucketNotFound, "bucket not found: "+missingBucket)
				rpctest.RequireStatusContains(t, req.call(bucket, true), rpcstatus.NotFound, "object not found")
			})
		}

		t.Run("BeginDeleteObject", func(t *testing.T) {
			deleteObject := func(bucket string, report bool) (*pb.BeginDeleteObjectResponse, error) {
				return endpoint.BeginDeleteObject(ctx, &pb.BeginDeleteObjectRequest{
					Header:              header,
					Bucket:              []byte(bucket),
					EncryptedObjectKey:  key,
					ReportMissingBucket: report,
				})
			}

			// Clients that don't ask delete nothing, as before.
			resp, err := deleteObject(missingBucket, false)
			require.NoError(t, err)
			require.Nil(t, resp.Object)

			_, err = deleteObject(missingBucket, true)
			rpctest.RequireStatusContains(t, err, rpcstatus.BucketNotFound, "bucket not found: "+missingBucket)

			resp, err = deleteObject(bucket, true)
			require.NoError(t, err)
			require.Nil(t, resp.Object)
		})
	})
}
