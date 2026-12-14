// Copyright (C) 2021 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase_test

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"storj.io/common/storj"
	"storj.io/common/testrand"
	"storj.io/storj/satellite/metabase"
)

func TestNodeAliasValuesGaps(t *testing.T) {
	// Gaps in the sequence should not require allocating a map when
	// populating the observer's values.
	entries := make([]metabase.NodeAliasEntry, 128)
	for i := range entries {
		entries[i] = metabase.NodeAliasEntry{
			ID:    storj.NodeID{byte(i + 1)},
			Alias: metabase.NodeAlias(41*i + 1),
		}
	}
	aliases := metabase.NewNodeAliasMap(entries)
	var values metabase.NodeAliasValues[int32]
	allocs := testing.AllocsPerRun(10, func() {
		values = metabase.NewNodeAliasValues[int32](aliases)
		for i, entry := range entries {
			values.Set(entry.Alias, int32(i+1))
		}
	})
	require.LessOrEqual(t, allocs, 1.0)
	for i, entry := range entries {
		require.Equal(t, int32(i+1), values.Get(entry.Alias))
		require.Zero(t, values.Get(entry.Alias-1))
	}
}

func TestNodeAliasMapMergeSparse(t *testing.T) {
	first, second := testrand.NodeID(), testrand.NodeID()
	aliases := metabase.NewNodeAliasMap([]metabase.NodeAliasEntry{{ID: first, Alias: 2}})
	aliases.Merge(metabase.NewNodeAliasMap([]metabase.NodeAliasEntry{{ID: second, Alias: 1}}))
	require.Equal(t, metabase.NodeAlias(2), aliases.Max())
	nodes, missing := aliases.Nodes([]metabase.NodeAlias{1, 2, 3})
	require.Equal(t, []storj.NodeID{second, first}, nodes)
	require.Equal(t, []metabase.NodeAlias{3}, missing)
}

func TestNodeAliasMapMergeOverlapping(t *testing.T) {
	zero, first, second := testrand.NodeID(), testrand.NodeID(), testrand.NodeID()
	high, stale := testrand.NodeID(), testrand.NodeID()
	m := metabase.NewNodeAliasMap([]metabase.NodeAliasEntry{
		{ID: high, Alias: math.MaxInt32},
		{ID: stale, Alias: 64},
		{ID: zero, Alias: 0},
	})
	other := metabase.NewNodeAliasMap([]metabase.NodeAliasEntry{
		{ID: second, Alias: 64},
		{ID: first, Alias: 63},
		{ID: high, Alias: math.MaxInt32},
	})
	m.Merge(other)

	nodes, missing := m.Nodes([]metabase.NodeAlias{-1, 0, 62, 63, 64, 65, math.MaxInt32})
	require.Equal(t, []storj.NodeID{zero, first, second, high}, nodes)
	require.Equal(t, []metabase.NodeAlias{-1, 62, 65}, missing)
	aliases, unknown := m.Aliases([]storj.NodeID{high, second, stale, first, zero})
	require.Equal(t, []metabase.NodeAlias{math.MaxInt32, 64, 63, 0}, aliases)
	require.Equal(t, []storj.NodeID{stale}, unknown)
	require.Equal(t, 4, m.Size())
	require.Equal(t, metabase.NodeAlias(math.MaxInt32), m.Max())
}

func TestNodeAliasMapNegativeEntry(t *testing.T) {
	good, bad := testrand.NodeID(), testrand.NodeID()
	aliases := metabase.NewNodeAliasMap([]metabase.NodeAliasEntry{
		{ID: bad, Alias: -1},
		{ID: good, Alias: 1},
	})
	require.Equal(t, 1, aliases.Size())
	_, ok := aliases.Alias(bad)
	require.False(t, ok)
	node, ok := aliases.Node(1)
	require.True(t, ok)
	require.Equal(t, good, node)
}

func TestNodeAliasMap(t *testing.T) {
	n1 := testrand.NodeID()
	n2 := testrand.NodeID()
	n3 := testrand.NodeID()

	nx1 := testrand.NodeID()
	nx2 := testrand.NodeID()

	{
		emptyMap := metabase.NewNodeAliasMap(nil)
		nodes, missing := emptyMap.Nodes([]metabase.NodeAlias{0, 1, 2})
		require.Empty(t, nodes)
		require.Equal(t, []metabase.NodeAlias{0, 1, 2}, missing)
	}
	{
		emptyMap := metabase.NewNodeAliasMap(nil)
		aliases, missing := emptyMap.Aliases([]storj.NodeID{n1, n2, n3})
		require.Empty(t, aliases)
		require.Equal(t, []storj.NodeID{n1, n2, n3}, missing)
	}

	{
		aggregate := metabase.NewNodeAliasMap(nil)
		alpha := metabase.NewNodeAliasMap([]metabase.NodeAliasEntry{
			{ID: n1, Alias: 1},
			{ID: n2, Alias: 2},
		})
		aggregate.Merge(alpha)
		beta := metabase.NewNodeAliasMap([]metabase.NodeAliasEntry{
			{ID: n3, Alias: 5},
		})
		aggregate.Merge(beta)

		aliases, missing := aggregate.Aliases([]storj.NodeID{n1, n2, n3})
		require.Empty(t, missing)
		require.Equal(t, []metabase.NodeAlias{1, 2, 5}, aliases)

		nodes2, missing2 := aggregate.Nodes([]metabase.NodeAlias{1, 2, 5})
		require.Empty(t, missing2)
		require.Equal(t, []storj.NodeID{n1, n2, n3}, nodes2)

		nodes3, missing3 := aggregate.Nodes([]metabase.NodeAlias{3, 4})
		require.Empty(t, nodes3)
		require.Equal(t, []metabase.NodeAlias{3, 4}, missing3)

	}

	m := metabase.NewNodeAliasMap([]metabase.NodeAliasEntry{
		{n1, 1},
		{n2, 2},
		{n3, 3},
	})
	require.NotNil(t, m)
	require.Equal(t, 3, m.Size())

	require.NotPanics(t, func() {
		_, ok := m.Node(-1)
		require.False(t, ok)
	})

	testNodes := []struct {
		in      []metabase.NodeAlias
		out     []storj.NodeID
		missing []metabase.NodeAlias
	}{
		{
			in: nil,
		},
		{
			in:  []metabase.NodeAlias{1, 3, 2},
			out: []storj.NodeID{n1, n3, n2},
		},
		{
			in:      []metabase.NodeAlias{5, 4},
			missing: []metabase.NodeAlias{5, 4},
		},
	}
	for _, test := range testNodes {
		out, missing := m.Nodes(test.in)

		if len(out) == 0 {
			out = nil
		}
		if len(missing) == 0 {
			missing = nil
		}

		require.EqualValues(t, test.out, out)
		require.EqualValues(t, test.missing, missing)
	}

	testAliases := []struct {
		in      []storj.NodeID
		out     []metabase.NodeAlias
		missing []storj.NodeID
	}{
		{
			in: nil,
		},
		{
			in:  []storj.NodeID{n1, n3, n2},
			out: []metabase.NodeAlias{1, 3, 2},
		},
		{
			in:      []storj.NodeID{nx2, nx1},
			missing: []storj.NodeID{nx2, nx1},
		},
		{
			in:      []storj.NodeID{n1, nx2, n3, nx1, n2},
			out:     []metabase.NodeAlias{1, 3, 2},
			missing: []storj.NodeID{nx2, nx1},
		},
	}
	for _, test := range testAliases {
		out, missing := m.Aliases(test.in)

		if len(out) == 0 {
			out = nil
		}
		if len(missing) == 0 {
			missing = nil
		}

		require.EqualValues(t, test.out, out)
		require.EqualValues(t, test.missing, missing)
	}
}

func TestNodeAliasMapCollidingPrefixes(t *testing.T) {
	// All IDs start at the last slot and have the same tag. Lookups must
	// wrap around the end of the table and find entries in the overflow map.
	entries := make([]metabase.NodeAliasEntry, 64)
	for i := range entries {
		entries[i] = metabase.NodeAliasEntry{
			ID:    storj.NodeID{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 20: byte(i)},
			Alias: metabase.NodeAlias(i * 101),
		}
	}
	m := metabase.NewNodeAliasMap(entries[:32])
	m.Merge(metabase.NewNodeAliasMap(entries[32:]))
	for _, entry := range entries {
		alias, ok := m.Alias(entry.ID)
		require.True(t, ok)
		require.Equal(t, entry.Alias, alias)

		entry.ID[21] = 1
		alias, ok = m.Alias(entry.ID)
		require.False(t, ok)
		require.Equal(t, metabase.NodeAlias(-1), alias)
	}
}

func TestNodeAliasMap_SamePrefix(t *testing.T) {
	n1 := storj.NodeID{0, 1, 2, 3, 1}
	n2 := storj.NodeID{0, 1, 2, 3, 2}
	n3 := storj.NodeID{0, 1, 2, 3, 3}

	nx1 := storj.NodeID{0, 1, 2, 3, 4}
	nx2 := storj.NodeID{0, 1, 2, 3, 5}

	{
		emptyMap := metabase.NewNodeAliasMap(nil)
		nodes, missing := emptyMap.Nodes([]metabase.NodeAlias{0, 1, 2})
		require.Empty(t, nodes)
		require.Equal(t, []metabase.NodeAlias{0, 1, 2}, missing)
	}
	{
		emptyMap := metabase.NewNodeAliasMap(nil)
		aliases, missing := emptyMap.Aliases([]storj.NodeID{n1, n2, n3})
		require.Empty(t, aliases)
		require.Equal(t, []storj.NodeID{n1, n2, n3}, missing)
	}

	{
		aggregate := metabase.NewNodeAliasMap(nil)
		alpha := metabase.NewNodeAliasMap([]metabase.NodeAliasEntry{
			{ID: n1, Alias: 1},
			{ID: n2, Alias: 2},
		})
		aggregate.Merge(alpha)
		beta := metabase.NewNodeAliasMap([]metabase.NodeAliasEntry{
			{ID: n3, Alias: 5},
		})
		aggregate.Merge(beta)

		aliases, missing := aggregate.Aliases([]storj.NodeID{n1, n2, n3})
		require.Empty(t, missing)
		require.Equal(t, []metabase.NodeAlias{1, 2, 5}, aliases)

		nodes2, missing2 := aggregate.Nodes([]metabase.NodeAlias{1, 2, 5})
		require.Empty(t, missing2)
		require.Equal(t, []storj.NodeID{n1, n2, n3}, nodes2)

		nodes3, missing3 := aggregate.Nodes([]metabase.NodeAlias{3, 4})
		require.Empty(t, nodes3)
		require.Equal(t, []metabase.NodeAlias{3, 4}, missing3)
	}

	m := metabase.NewNodeAliasMap([]metabase.NodeAliasEntry{
		{n1, 1},
		{n2, 2},
		{n3, 3},
	})
	require.NotNil(t, m)
	require.Equal(t, 3, m.Size())

	testNodes := []struct {
		in      []metabase.NodeAlias
		out     []storj.NodeID
		missing []metabase.NodeAlias
	}{
		{
			in: nil,
		},
		{
			in:  []metabase.NodeAlias{1, 3, 2},
			out: []storj.NodeID{n1, n3, n2},
		},
		{
			in:      []metabase.NodeAlias{5, 4},
			missing: []metabase.NodeAlias{5, 4},
		},
	}
	for _, test := range testNodes {
		out, missing := m.Nodes(test.in)

		if len(out) == 0 {
			out = nil
		}
		if len(missing) == 0 {
			missing = nil
		}

		require.EqualValues(t, test.out, out)
		require.EqualValues(t, test.missing, missing)
	}

	testAliases := []struct {
		in      []storj.NodeID
		out     []metabase.NodeAlias
		missing []storj.NodeID
	}{
		{
			in: nil,
		},
		{
			in:  []storj.NodeID{n1, n3, n2},
			out: []metabase.NodeAlias{1, 3, 2},
		},
		{
			in:      []storj.NodeID{nx2, nx1},
			missing: []storj.NodeID{nx2, nx1},
		},
		{
			in:      []storj.NodeID{n1, nx2, n3, nx1, n2},
			out:     []metabase.NodeAlias{1, 3, 2},
			missing: []storj.NodeID{nx2, nx1},
		},
	}
	for _, test := range testAliases {
		out, missing := m.Aliases(test.in)

		if len(out) == 0 {
			out = nil
		}
		if len(missing) == 0 {
			missing = nil
		}

		require.EqualValues(t, test.out, out)
		require.EqualValues(t, test.missing, missing)
	}
}

func BenchmarkNodeAliasMap(b *testing.B) {
	var entries []metabase.NodeAliasEntry
	for i := 0; i < 20000; i++ {
		entries = append(entries, metabase.NodeAliasEntry{
			ID:    testrand.NodeID(),
			Alias: metabase.NodeAlias(i * 3 / 2),
		})
	}

	m := metabase.NewNodeAliasMap(entries)

	testindexes := []int{}
	for i := 0; i < 100; i++ {
		testindexes = append(testindexes, testrand.Intn(len(entries)))
	}

	b.Run("Alias", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			for _, ix := range testindexes {
				entry := &entries[ix]
				alias, ok := m.Alias(entry.ID)
				if !ok || alias != entry.Alias {
					b.Fatal("wrong result")
				}
			}
		}
	})

	b.Run("ID", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			for _, ix := range testindexes {
				entry := &entries[ix]
				id, ok := m.Node(entry.Alias)
				if !ok || id != entry.ID {
					b.Fatal("wrong result")
				}
			}
		}
	})
}

// BenchmarkNodeAliasMapSparse exercises the whole map with gaps between aliases.
func BenchmarkNodeAliasMapSparse(b *testing.B) {
	// Use a single deterministic stream so each benchmark sees the same keys.
	rng := rand.NewChaCha8([32]byte{})
	entries := make([]metabase.NodeAliasEntry, 120000)
	for i := range entries {
		_, _ = rng.Read(entries[i].ID[:31])
		entries[i].Alias = metabase.NodeAlias(41*i + 1)
	}
	rand.New(rng).Shuffle(len(entries), func(i, j int) { entries[i], entries[j] = entries[j], entries[i] })

	b.Run("Build", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			metabase.NewNodeAliasMap(entries)
		}
	})

	m := metabase.NewNodeAliasMap(entries)
	b.Run("Node", func(b *testing.B) {
		i := 0
		for b.Loop() {
			entry := &entries[i]
			if id, ok := m.Node(entry.Alias); !ok || id != entry.ID {
				b.Fatal("wrong node ID")
			}
			i = (i + 1) % len(entries)
		}
	})
	b.Run("Alias", func(b *testing.B) {
		i := 0
		for b.Loop() {
			entry := &entries[i]
			if alias, ok := m.Alias(entry.ID); !ok || alias != entry.Alias {
				b.Fatal("wrong alias")
			}
			i = (i + 1) % len(entries)
		}
	})
}
