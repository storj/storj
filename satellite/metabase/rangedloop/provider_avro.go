// Copyright (C) 2025 Storj Labs, Inc.
// See LICENSE for copying information.

package rangedloop

import (
	"context"
	"errors"
	"io"
	"sync/atomic"

	"github.com/linkedin/goavro/v2"
	"github.com/zeebo/errs"

	"storj.io/storj/satellite/metabase"
	"storj.io/storj/satellite/metabase/avrometabase"
)

var _ (RangeSplitter) = (*AvroSegmentsSplitter)(nil)
var _ (SegmentProvider) = (*AvroSegmentProvider)(nil)

var stopErr = errs.New("stop")

// AvroSegmentsSplitter segments splitter for Avro files.
type AvroSegmentsSplitter struct {
	newIterators func() (segments, aliases avrometabase.ReaderIterator)
}

// NewAvroSegmentsSplitter opens fresh segment and node alias iterators for each pass.
func NewAvroSegmentsSplitter(newIterators func() (segments, aliases avrometabase.ReaderIterator)) *AvroSegmentsSplitter {
	return &AvroSegmentsSplitter{newIterators: newIterators}
}

// ReadsSnapshot is always true: the Avro export is a single snapshot of the
// segments by construction.
func (s *AvroSegmentsSplitter) ReadsSnapshot() bool { return true }

// CreateRanges creates ranges for the given number of ranges and batch size.
func (s *AvroSegmentsSplitter) CreateRanges(ctx context.Context, nRanges int, batchSize int) (_ []SegmentProvider, err error) {
	defer mon.Task()(&ctx)(&err)

	if nRanges <= 0 {
		nRanges = 1
	}

	segments, aliases := s.newIterators()
	// Providers share the segment iterator. A worker reaching EOF can
	// still have siblings reading previously opened objects.
	var release func() error
	if closer, ok := segments.(io.Closer); ok {
		defer func() {
			if err != nil {
				err = errs.Combine(err, closer.Close())
			}
		}()
		var remaining atomic.Int64
		remaining.Store(int64(nRanges))
		release = func() error {
			if remaining.Add(-1) == 0 {
				return closer.Close()
			}
			return nil
		}
	}

	nodeAliases := []metabase.NodeAliasEntry{}
	iterator := avrometabase.NewNodeAliasesIterator(aliases)
	for nodeAlias, err := range iterator.Iterate(ctx) {
		if err != nil {
			return nil, Error.Wrap(err)
		}

		nodeAliases = append(nodeAliases, nodeAlias)
	}

	providers := make([]SegmentProvider, nRanges)
	for i := 0; i < nRanges; i++ {
		providers[i] = &AvroSegmentProvider{
			segmentsAvroIterator: segments,
			release:              release,
			nodeAliasCache:       metabase.NewNodeAliasCache(&readOnlyNodeAliasDB{entries: nodeAliases}, true),
			batchSize:            batchSize,
		}
	}

	return providers, nil
}

// AvroSegmentProvider provides segments from Avro files.
type AvroSegmentProvider struct {
	segmentsAvroIterator avrometabase.ReaderIterator
	release              func() error
	nodeAliasCache       *metabase.NodeAliasCache

	batchSize int
}

// Range returns a provider range.
// It is always empty because with Avro files we cannot do exact split.
func (p *AvroSegmentProvider) Range() UUIDRange {
	return UUIDRange{}
}

// Iterate iterates over segments.
func (p *AvroSegmentProvider) Iterate(ctx context.Context, fn func([]Segment) error) (err error) {
	defer mon.Task()(&ctx)(&err)

	if p.release != nil {
		defer func() { err = errs.Combine(err, p.release()) }()
	}

	for {
		err := func() (err error) {
			reader, err := p.segmentsAvroIterator.Next(ctx)
			if err != nil {
				return err
			}
			if reader == nil {
				return stopErr
			}

			defer func() {
				err = errs.Combine(err, reader.Close())
			}()

			ocfr, err := goavro.NewOCFReader(reader)
			if err != nil {
				return errs.New("failed to create Avro reader: %v", err)
			}

			segments := make([]Segment, 0, p.batchSize)
			for ocfr.Scan() {
				record, err := ocfr.Read()
				if err != nil {
					return errs.New("failed to read Avro record: %v", err)
				}

				if recMap, ok := record.(map[string]any); ok {
					entry, err := avrometabase.SegmentFromRecord(ctx, recMap, p.nodeAliasCache)
					if err != nil {
						return errs.Wrap(err)
					}

					segments = append(segments, Segment(entry))

					if len(segments) >= p.batchSize {
						if err := fn(segments); err != nil {
							return err
						}
						segments = segments[:0]
					}
				} else {
					return errs.New("Avro record is not a map[string]any")
				}
			}

			if err := ocfr.Err(); err != nil {
				return errs.Wrap(err)
			}
			if len(segments) > 0 {
				if err := fn(segments); err != nil {
					return err
				}
			}

			return nil
		}()
		if errors.Is(err, stopErr) {
			break
		}
		if err != nil {
			return errs.Wrap(err)
		}
	}

	return nil
}

type readOnlyNodeAliasDB struct {
	entries []metabase.NodeAliasEntry
}

func (db *readOnlyNodeAliasDB) EnsureNodeAliases(ctx context.Context, opts metabase.EnsureNodeAliases) error {
	return errs.New("not implemented")
}

func (db *readOnlyNodeAliasDB) ListNodeAliases(ctx context.Context) (_ []metabase.NodeAliasEntry, err error) {
	return db.entries, nil
}
func (db *readOnlyNodeAliasDB) GetNodeAliasEntries(ctx context.Context, opts metabase.GetNodeAliasEntries) (_ []metabase.NodeAliasEntry, err error) {
	return nil, errs.New("not implemented")
}
