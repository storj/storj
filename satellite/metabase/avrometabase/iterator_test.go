// Copyright (C) 2025 Storj Labs, Inc.
// See LICENSE for copying information.

package avrometabase_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"storj.io/common/testcontext"
	"storj.io/storj/satellite/metabase/avrometabase"
)

type closingIterator struct {
	avrometabase.ReaderIterator
	closes int
}

func (it *closingIterator) Close() error {
	it.closes++
	return nil
}

func TestObjectsIteratorEarlyStop(t *testing.T) {
	files := &closingIterator{ReaderIterator: avrometabase.NewFileIterator("testdata/objects-test.avro")}
	objects := avrometabase.NewObjectIterator(files)
	for _, err := range objects.Iterate(t.Context()) {
		require.NoError(t, err)
		break
	}
	require.Equal(t, 1, files.closes)
}

func TestGCSIteratorClose(t *testing.T) {
	it := avrometabase.NewGCSIterator("bucket", "*.avro")
	require.NoError(t, it.Close())
	require.NoError(t, it.Close())
	_, err := it.Next(t.Context())
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestIteratorInitError(t *testing.T) {
	t.Setenv("STORAGE_EMULATOR_HOST", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing.json"))
	for _, it := range []avrometabase.ReaderIterator{
		avrometabase.NewGCSIterator("bucket", "*.avro"),
		avrometabase.NewFileIterator("["),
	} {
		for range 2 {
			reader, err := it.Next(t.Context())
			require.Error(t, err)
			require.Nil(t, reader)
		}
	}
}

func TestObjectsIteratorTruncatedFile(t *testing.T) {
	data, err := os.ReadFile("testdata/objects-test.avro")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "objects.avro")
	require.NoError(t, os.WriteFile(path, data[:len(data)-1], 0600))

	objects := avrometabase.NewObjectIterator(avrometabase.NewFileIterator(path))
	for _, err := range objects.Iterate(t.Context()) {
		if err != nil {
			require.ErrorContains(t, err, "unexpected EOF")
			return
		}
	}
	t.Fatal("iterator reached the end of a truncated Avro file without reporting an error")
}

func TestObjectsIterator(t *testing.T) {
	// this test is not perfect as uses export from QA environment but
	// still gives a chance to verify that parsing works as expected.

	ctx := testcontext.New(t)

	readerIterator := avrometabase.NewFileIterator("testdata/objects-test.avro")
	objectsIterator := avrometabase.NewObjectIterator(readerIterator)

	count := 0
	for object, err := range objectsIterator.Iterate(ctx) {
		require.NoError(t, err)

		require.False(t, object.ProjectID.IsZero())
		require.NotEmpty(t, object.BucketName)
		require.NotEmpty(t, object.ObjectKey)
		require.NotZero(t, object.Version)
		require.NotZero(t, object.CreatedAt)
		require.NotZero(t, object.Encryption)

		count++
	}
	require.Equal(t, 50, count)
}
