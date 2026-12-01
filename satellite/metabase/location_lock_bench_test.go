// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"storj.io/common/testcontext"
	"storj.io/common/testrand"
	"storj.io/storj/satellite/metabase"
	"storj.io/storj/satellite/metabase/metabasetest"
)

// BenchmarkLocationLocks measures the writes that lock their object's location.
func BenchmarkLocationLocks(b *testing.B) {
	metabasetest.Bench(b, func(ctx *testcontext.Context, b *testing.B, db *metabase.DB) {
		inline := func(obj metabase.ObjectStream, versioned bool) error {
			_, err := db.CommitInlineObject(ctx, metabase.CommitInlineObject{
				ObjectStream: obj,
				Encryption:   metabasetest.DefaultEncryption,
				CommitInlineSegment: metabase.CommitInlineSegment{
					EncryptedKey:      testrand.Bytes(32),
					EncryptedKeyNonce: testrand.Bytes(32),
					PlainSize:         16,
					InlineData:        testrand.Bytes(16),
				},
				Versioned: versioned,
			})
			return err
		}
		newStream := func() metabase.ObjectStream {
			obj := metabasetest.RandObjectStream()
			obj.Version = 0
			return obj
		}

		for _, versioned := range []bool{false, true} {
			suffix := " unversioned"
			if versioned {
				suffix = " versioned"
			}

			b.Run("CommitInlineObject"+suffix, func(b *testing.B) {
				for b.Loop() {
					require.NoError(b, inline(newStream(), versioned))
				}
			})

			b.Run("CommitObject"+suffix, func(b *testing.B) {
				for b.Loop() {
					b.StopTimer()
					obj := metabasetest.RandObjectStream()
					metabasetest.CreatePendingObject(ctx, b, db, obj, 0)
					b.StartTimer()
					_, err := db.CommitObject(ctx, metabase.CommitObject{ObjectStream: obj, Versioned: versioned})
					require.NoError(b, err)
				}
			})
		}

		for _, tc := range []struct {
			name                 string
			versioned, suspended bool
		}{
			{name: "unversioned"},
			{name: "versioned", versioned: true},
			{name: "suspended", suspended: true},
		} {
			b.Run("DeleteObjectLastCommitted "+tc.name, func(b *testing.B) {
				for b.Loop() {
					b.StopTimer()
					obj := newStream()
					require.NoError(b, inline(obj, tc.versioned))
					b.StartTimer()
					_, err := db.DeleteObjectLastCommitted(ctx, metabase.DeleteObjectLastCommitted{
						ObjectLocation: obj.Location(),
						Versioned:      tc.versioned,
						Suspended:      tc.suspended,
					})
					require.NoError(b, err)
				}
			})
		}

		b.Run("CommitInlineObject parallel same key", func(b *testing.B) {
			obj := newStream()
			b.SetParallelism(2)
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					stream := obj
					stream.StreamID = testrand.UUID()
					// require can't stop the benchmark from these goroutines.
					if !assert.NoError(b, inline(stream, false)) {
						return
					}
				}
			})
		})

		b.Run("CommitInlineObject parallel different keys", func(b *testing.B) {
			b.SetParallelism(2)
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if !assert.NoError(b, inline(newStream(), false)) {
						return
					}
				}
			})
		})
	})
}
