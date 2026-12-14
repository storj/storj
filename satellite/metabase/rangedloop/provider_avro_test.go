// Copyright (C) 2025 Storj Labs, Inc.
// See LICENSE for copying information.

package rangedloop_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"storj.io/common/storj"
	"storj.io/common/testcontext"
	"storj.io/common/uuid"
	"storj.io/storj/satellite/metabase/avrometabase"
	"storj.io/storj/satellite/metabase/rangedloop"
	"storj.io/storj/satellite/metabase/rangedloop/rangedlooptest"
)

type closableAvroIterator struct {
	avrometabase.ReaderIterator
	closes int
}

func (it *closableAvroIterator) Close() error {
	it.closes++
	return nil
}

func TestAvroSharedIteratorEarlyStop(t *testing.T) {
	files := &closableAvroIterator{ReaderIterator: avrometabase.NewFileIterator("testdata/*segments.avro*")}
	aliases := &closableAvroIterator{ReaderIterator: avrometabase.NewFileIterator("testdata/*node_aliases.avro*")}
	splitter := rangedloop.NewAvroSegmentsSplitter(func() (segments, nodes avrometabase.ReaderIterator) {
		return files, aliases
	})
	providers, err := splitter.CreateRanges(t.Context(), 2, 1)
	require.NoError(t, err)
	stop := errors.New("stop pass")
	err = providers[0].Iterate(t.Context(), func([]rangedloop.Segment) error { return stop })
	require.ErrorIs(t, err, stop)
	require.Zero(t, files.closes)
	require.NoError(t, providers[1].Iterate(t.Context(), func([]rangedloop.Segment) error { return nil }))
	require.Equal(t, 1, files.closes)
	require.Equal(t, 1, aliases.closes)
}

func TestAvroAliasFailureClosesIterators(t *testing.T) {
	files := &closableAvroIterator{ReaderIterator: avrometabase.NewFileIterator("testdata/*segments.avro*")}
	aliases := &closableAvroIterator{ReaderIterator: avrometabase.NewFileIterator("[")}
	splitter := rangedloop.NewAvroSegmentsSplitter(func() (segments, nodes avrometabase.ReaderIterator) {
		return files, aliases
	})
	_, err := splitter.CreateRanges(t.Context(), 2, 1)
	require.Error(t, err)
	require.Equal(t, 1, files.closes)
	require.Equal(t, 1, aliases.closes)
}

func TestAvroTruncatedFile(t *testing.T) {
	data, err := os.ReadFile("testdata/segments.avro-00000-of-00001")
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "1.avro"), data, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "2.avro"), data[:len(data)-1], 0600))

	splitter := rangedloop.NewAvroSegmentsSplitter(func() (segments, aliases avrometabase.ReaderIterator) {
		return avrometabase.NewFileIterator(filepath.Join(dir, "*.avro")),
			avrometabase.NewFileIterator("testdata/*node_aliases.avro*")
	})
	finished := false
	observer := &rangedlooptest.CallbackObserver{
		OnFinish: func(context.Context) error {
			finished = true
			return nil
		},
	}
	service := rangedloop.NewService(zaptest.NewLogger(t), rangedloop.Config{BatchSize: 3}, splitter, []rangedloop.Observer{observer})
	defer func() { require.NoError(t, service.Close()) }()
	_, err = service.RunOnce(t.Context())
	require.ErrorContains(t, err, "unexpected EOF")
	require.False(t, finished)
}

type failingCloseIterator struct{ avrometabase.ReaderIterator }

func (it failingCloseIterator) Next(ctx context.Context) (io.ReadCloser, error) {
	reader, err := it.ReaderIterator.Next(ctx)
	if reader == nil || err != nil {
		return reader, err
	}
	return failingCloseReader{reader}, nil
}

type failingCloseReader struct{ io.ReadCloser }

func (r failingCloseReader) Close() error {
	return errors.Join(r.ReadCloser.Close(), errors.New("Avro close failed"))
}

func TestAvroCloseError(t *testing.T) {
	splitter := rangedloop.NewAvroSegmentsSplitter(func() (segments, aliases avrometabase.ReaderIterator) {
		return failingCloseIterator{avrometabase.NewFileIterator("testdata/*segments.avro*")},
			avrometabase.NewFileIterator("testdata/*node_aliases.avro*")
	})
	providers, err := splitter.CreateRanges(t.Context(), 1, 3)
	require.NoError(t, err)
	err = providers[0].Iterate(t.Context(), func([]rangedloop.Segment) error { return nil })
	require.ErrorContains(t, err, "Avro close failed")
}

func TestAvro(t *testing.T) {
	// this test is using Avro files exported from a change stream
	// test data was created manually and contains:
	// * 10 segments
	// * 10 segments with expiration date set
	// * corrsponding nodes	aliases

	ctx := testcontext.New(t)
	for _, batchSize := range []int{0, 1, 2, 3, 5, 10, 100} {
		config := rangedloop.Config{
			Parallelism: 2,
			BatchSize:   batchSize,
		}

		splitter := rangedloop.NewAvroSegmentsSplitter(func() (segments, aliases avrometabase.ReaderIterator) {
			return avrometabase.NewFileIterator("testdata/*segments.avro*"),
				avrometabase.NewFileIterator("testdata/*node_aliases.avro*")
		})

		segments := []rangedloop.Segment{}

		mu := sync.Mutex{}
		callbackObserver := &rangedlooptest.CallbackObserver{
			OnProcess: func(ctx context.Context, s []rangedloop.Segment) error {
				mu.Lock()
				defer mu.Unlock()
				segments = append(segments, s...)
				return nil
			},
		}

		service := rangedloop.NewService(zaptest.NewLogger(t), config, splitter, []rangedloop.Observer{
			callbackObserver,
		})

		_, err := service.RunOnce(ctx)
		require.NoError(t, err)

		require.Equal(t, 20, len(segments))

		expiredCount := 0
		for _, segment := range segments {
			require.NotEqual(t, uuid.UUID{}, segment.StreamID)
			require.NotZero(t, segment.CreatedAt)
			require.NotEqual(t, storj.RedundancyScheme{}, segment.Redundancy)
			require.NotZero(t, segment.EncryptedSize)
			require.NotZero(t, segment.PlainSize)
			require.NotEmpty(t, segment.RootPieceID)
			require.NotEmpty(t, segment.AliasPieces)
			require.NotEmpty(t, segment.Pieces)
			require.Equal(t, "avro", segment.Source)

			if segment.ExpiresAt != nil {
				expiredCount++
			}
		}
		require.Equal(t, 10, expiredCount)

		// A sharded GC run makes another pass over the same export.
		segments = nil
		_, err = service.RunOnce(ctx)
		require.NoError(t, err)
		require.Len(t, segments, 20)
		require.NoError(t, service.Close())
	}
}
