// Copyright (C) 2025 Storj Labs, Inc.
// See LICENSE for copying information.

package avrometabase

import (
	"context"
	"errors"
	"io"
	"iter"
	"os"
	"path/filepath"
	"sync"

	"cloud.google.com/go/storage"
	"github.com/linkedin/goavro/v2"
	"github.com/zeebo/errs"
	"google.golang.org/api/iterator"

	"storj.io/storj/satellite/metabase"
)

var stopErr = errs.New("stop")

// ReaderIterator is an iterator over Avro files. If it implements io.Closer,
// the owner must close it once all readers have finished.
type ReaderIterator interface {
	Next(ctx context.Context) (io.ReadCloser, error)
}

// FileIterator is an iterator over Avro files on disk.
type FileIterator struct {
	pattern string

	initOnce sync.Once
	initErr  error

	mu           sync.Mutex
	files        []string
	currentIndex int
}

// NewFileIterator creates a new FileIterator.
func NewFileIterator(pattern string) ReaderIterator {
	return &FileIterator{
		pattern: pattern,
	}
}

// Next returns the next Avro file.
func (a *FileIterator) Next(ctx context.Context) (io.ReadCloser, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.initOnce.Do(func() {
		a.files, a.initErr = filepath.Glob(a.pattern)
	})
	if a.initErr != nil {
		return nil, errs.New("failed to get files list: %w", a.initErr)
	}

	if a.currentIndex >= len(a.files) {
		return nil, nil
	}

	file, err := os.Open(a.files[a.currentIndex])
	if err != nil {
		return nil, err
	}

	a.currentIndex++

	return file, nil
}

// GCSIterator is an iterator over Avro files in GCS.
type GCSIterator struct {
	bucket  string
	pattern string

	initOnce sync.Once
	initErr  error

	closed   bool
	client   *storage.Client
	mu       sync.Mutex
	iterator *storage.ObjectIterator
}

// NewGCSIterator creates a new GCSIterator.
func NewGCSIterator(bucket, pattern string) *GCSIterator {
	return &GCSIterator{
		bucket:  bucket,
		pattern: pattern,
	}
}

// Close releases the client after the last consumer finishes.
func (a *GCSIterator) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	if a.client != nil {
		return a.client.Close()
	}
	return nil
}

// Next returns the next Avro file. Call Close when all consumers are done.
func (a *GCSIterator) Next(ctx context.Context) (io.ReadCloser, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, io.ErrClosedPipe
	}

	a.initOnce.Do(func() {
		a.client, a.initErr = storage.NewClient(ctx)
		if a.initErr != nil {
			return
		}

		a.iterator = a.client.Bucket(a.bucket).Objects(ctx, &storage.Query{
			MatchGlob: a.pattern,
		})
	})
	if a.initErr != nil {
		return nil, errs.New("failed to create GCS storage client: %w", a.initErr)
	}

	attr, err := a.iterator.Next()
	if err != nil {
		if errors.Is(err, iterator.Done) {
			return nil, nil
		}
		return nil, errs.New("failed to get next GCS object: %v", err)
	}

	reader, err := a.client.Bucket(a.bucket).Object(attr.Name).NewReader(ctx)
	if err != nil {
		return nil, errs.New("failed to create GCS object reader: %v", err)
	}
	return reader, nil
}

// iterateAvroRecords is a generic helper for iterating over Avro records.
func iterateAvroRecords[T any](ctx context.Context, readerIterator ReaderIterator, parseRecord func(context.Context, map[string]any) (T, error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		// Close on parse errors and early stops as well as end of input.
		// Only exhaustion permits a final yield to report a close error.
		exhausted := false
		if closer, ok := readerIterator.(io.Closer); ok {
			defer func() {
				if err := closer.Close(); err != nil && exhausted {
					var zero T
					yield(zero, errs.Wrap(err))
				}
			}()
		}

		for {
			err := func() (err error) {
				reader, err := readerIterator.Next(ctx)
				if err != nil {
					return err
				}

				if reader == nil {
					exhausted = true
					return stopErr
				}

				defer func() {
					err = errs.Combine(err, reader.Close())
				}()

				ocfReader, err := goavro.NewOCFReader(reader)
				if err != nil {
					return errs.New("failed to create Avro reader: %v", err)
				}

				for ocfReader.Scan() {
					record, err := ocfReader.Read()
					if err != nil {
						return errs.New("failed to read Avro record: %v", err)
					}

					if recMap, ok := record.(map[string]any); ok {
						entry, err := parseRecord(ctx, recMap)
						if err != nil {
							return errs.New("failed to parse Avro record: %v", err)
						}
						if !yield(entry, nil) {
							return stopErr
						}
					}
				}
				return errs.Wrap(ocfReader.Err())
			}()
			if errors.Is(err, stopErr) {
				break
			}
			if err != nil {
				var zero T
				yield(zero, errs.Wrap(err))
				return
			}
		}
	}
}

// ObjectIterator is an iterator over RawObjects in Avro files.
type ObjectIterator struct {
	readerIterator ReaderIterator
}

// NewObjectIterator creates a new ObjectIterator.
func NewObjectIterator(reader ReaderIterator) *ObjectIterator {
	return &ObjectIterator{
		readerIterator: reader,
	}
}

// Iterate iterates over all RawObjects.
func (oi *ObjectIterator) Iterate(ctx context.Context) iter.Seq2[metabase.RawObject, error] {
	return iterateAvroRecords(ctx, oi.readerIterator, ObjectFromRecord)
}

// NodeAliasesIterator is an iterator over NodeAliases in Avro files.
type NodeAliasesIterator struct {
	readerIterator ReaderIterator
}

// NewNodeAliasesIterator creates a new NodeAliasesIterator.
func NewNodeAliasesIterator(reader ReaderIterator) *NodeAliasesIterator {
	return &NodeAliasesIterator{
		readerIterator: reader,
	}
}

// Iterate iterates over all NodeAliasEntry.
func (nai *NodeAliasesIterator) Iterate(ctx context.Context) iter.Seq2[metabase.NodeAliasEntry, error] {
	return iterateAvroRecords(ctx, nai.readerIterator, NodeAliasFromRecord)
}
