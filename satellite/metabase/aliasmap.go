// Copyright (C) 2021 Storj Labs, Inc.
// See LICENSE for copying information.

package metabase

import (
	"encoding/binary"
	"math/bits"

	"storj.io/common/storj"
)

// NodeAliasValues stores observer values by alias, with a map for outliers.
type NodeAliasValues[T any] struct {
	dense  []T
	sparse map[NodeAlias]T
}

// NewNodeAliasValues covers gaps in the alias sequence so observers can
// use a slice lookup for each piece. Like the alias bitmap, cover at most
// 64 aliases per node, plus the slot for alias zero.
func NewNodeAliasValues[T any](aliases *NodeAliasMap) NodeAliasValues[T] {
	if aliases.Size() == 0 {
		return NodeAliasValues[T]{}
	}
	limit := min(int64(aliases.Max()), 64*int64(aliases.Size()))
	return NodeAliasValues[T]{dense: make([]T, limit+1)}
}

// Set assigns a value to a nonnegative alias.
func (v *NodeAliasValues[T]) Set(alias NodeAlias, value T) {
	if alias < 0 {
		return
	}
	if int(alias) < len(v.dense) {
		v.dense[alias] = value
		return
	}
	if v.sparse == nil {
		v.sparse = make(map[NodeAlias]T)
	}
	v.sparse[alias] = value
}

// Get returns the stored value or the zero value for an unknown alias.
func (v *NodeAliasValues[T]) Get(alias NodeAlias) T {
	if uint(alias) < uint(len(v.dense)) {
		return v.dense[alias]
	}
	return v.sparse[alias]
}

// NodeAliasMap contains bidirectional mappings between node IDs and aliases.
// Snapshots share immutable data. Merge replaces the receiver's snapshot.
type NodeAliasMap struct {
	entries  []NodeAliasEntry
	blocks   []aliasBlock
	outliers map[NodeAlias]uint32
	maxAlias NodeAlias

	slots    []nodeIDSlot
	overflow map[storj.NodeID]NodeAlias
}

// An aliasBlock covers 64 consecutive aliases. Each set bit accounts for
// one entry, starting at base, in increasing alias order.
type aliasBlock struct {
	present uint64
	base    uint32
}

// NewNodeAliasMap creates a new alias map, ignoring entries with negative aliases.
func NewNodeAliasMap(entries []NodeAliasEntry) *NodeAliasMap {
	return newNodeAliasMap(entries, nil)
}

func newNodeAliasMap(entries []NodeAliasEntry, previous *NodeAliasMap) *NodeAliasMap {
	m := &NodeAliasMap{maxAlias: -1}
	var old []NodeAliasEntry
	if previous != nil {
		old = previous.entries
		m.maxAlias = previous.maxAlias
	}
	for i := range entries {
		m.maxAlias = max(m.maxAlias, entries[i].Alias)
	}

	// Limit the bitmap to one word per input entry. A single high alias
	// should never force us to allocate space for all preceding aliases.
	blockCount := min((int(m.maxAlias)>>6)+1, len(entries)+len(old))
	m.blocks = make([]aliasBlock, blockCount)
	groups := [2][]NodeAliasEntry{entries, old}
	for _, group := range groups {
		for i := range group {
			a := group[i].Alias
			if a < 0 {
				continue
			}
			if int(a>>6) < blockCount {
				m.blocks[a>>6].present |= uint64(1) << (a & 63)
			} else {
				if m.outliers == nil {
					m.outliers = make(map[NodeAlias]uint32)
				}
				m.outliers[a] = 0
			}
		}
	}

	// Count each alias once, even when a refresh overlaps the old snapshot.
	var count uint32
	for i := range m.blocks {
		m.blocks[i].base = count
		count += uint32(bits.OnesCount64(m.blocks[i].present))
	}
	for a := range m.outliers {
		m.outliers[a] = count
		count++
	}

	m.entries = make([]NodeAliasEntry, count)
	for _, group := range groups {
		for _, entry := range group {
			if entry.Alias >= 0 {
				pos, _ := m.position(entry.Alias)
				m.entries[pos] = entry
			}
		}
	}
	m.indexNodeIDs()
	return m
}

// Merge adds the entries in other to m. For overlapping aliases, other wins.
func (m *NodeAliasMap) Merge(other *NodeAliasMap) {
	if other.Size() == 0 {
		return
	}
	if m.Size() == 0 {
		*m = *other
		return
	}
	*m = *newNodeAliasMap(m.entries, other)
}

func (m *NodeAliasMap) position(alias NodeAlias) (uint32, bool) {
	block := uint(alias) >> 6
	if block >= uint(len(m.blocks)) {
		pos, ok := m.outliers[alias]
		return pos, ok
	}

	b := m.blocks[block]
	bit := uint64(1) << (alias & 63)
	// Count the aliases preceding this one within the block.
	return b.base + uint32(bits.OnesCount64(b.present&(bit-1))), b.present&bit != 0
}

// Node returns NodeID for the given alias.
func (m *NodeAliasMap) Node(alias NodeAlias) (storj.NodeID, bool) {
	pos, ok := m.position(alias)
	if !ok {
		return storj.NodeID{}, false
	}
	id := m.entries[pos].ID
	return id, !id.IsZero()
}

// Limit the work for IDs with a common prefix. Longer clusters go into
// a Go map keyed by the full ID.
const nodeIDProbes = 8

type nodeIDSlot struct {
	tag uint32
	row uint32 // index into entries plus one, or zero for an empty slot
}

// Node IDs are hashes. Use the first four bytes for the starting slot
// and the next four to skip unlikely matches without loading a whole ID.
func (m *NodeAliasMap) indexNodeIDs() {
	if len(m.entries) == 0 {
		return
	}

	// A power of two with at least two slots per node keeps probes short.
	m.slots = make([]nodeIDSlot, 1<<bits.Len(2*uint(len(m.entries))-1))
	mask := uint32(len(m.slots) - 1)
next:
	for i := range m.entries {
		entry := &m.entries[i]
		start := binary.LittleEndian.Uint32(entry.ID[:4])
		for probe := uint32(0); probe < nodeIDProbes; probe++ {
			slot := &m.slots[(start+probe)&mask]
			if slot.row == 0 {
				slot.tag = binary.LittleEndian.Uint32(entry.ID[4:8])
				slot.row = uint32(i + 1)
				continue next
			}
		}

		if m.overflow == nil {
			m.overflow = make(map[storj.NodeID]NodeAlias)
		}
		m.overflow[entry.ID] = entry.Alias
	}
}

// Alias returns the alias for the given node ID.
func (m *NodeAliasMap) Alias(node storj.NodeID) (NodeAlias, bool) {
	if len(m.slots) == 0 {
		return -1, false
	}

	mask := uint32(len(m.slots) - 1)
	start := binary.LittleEndian.Uint32(node[:4])
	tag := binary.LittleEndian.Uint32(node[4:8])
	for probe := uint32(0); probe < nodeIDProbes; probe++ {
		slot := m.slots[(start+probe)&mask]
		if slot.row == 0 {
			return -1, false
		}
		if slot.tag == tag {
			entry := &m.entries[slot.row-1]
			if entry.ID == node {
				return entry.Alias, true
			}
		}
	}

	if alias, ok := m.overflow[node]; ok {
		return alias, true
	}
	return -1, false
}

// Nodes returns NodeID-s for the given aliases and aliases that are not in this map.
func (m *NodeAliasMap) Nodes(aliases []NodeAlias) (xs []storj.NodeID, missing []NodeAlias) {
	xs = make([]storj.NodeID, 0, len(aliases))
	for _, p := range aliases {
		if x, ok := m.Node(p); ok {
			xs = append(xs, x)
		} else {
			missing = append(missing, p)
		}
	}
	return xs, missing
}

// Aliases returns aliases-s for the given node ID-s and node ID-s that are not in this map.
func (m *NodeAliasMap) Aliases(nodes []storj.NodeID) (xs []NodeAlias, missing []storj.NodeID) {
	xs = make([]NodeAlias, 0, len(nodes))
	for _, n := range nodes {
		if x, ok := m.Alias(n); ok {
			xs = append(xs, x)
		} else {
			missing = append(missing, n)
		}
	}
	return xs, missing
}

// ContainsAll returns true when the table contains all entries.
func (m *NodeAliasMap) ContainsAll(nodeIDs []storj.NodeID, nodeAliases []NodeAlias) bool {
	for _, id := range nodeIDs {
		if _, ok := m.Alias(id); !ok {
			return false
		}
	}
	for _, alias := range nodeAliases {
		if _, ok := m.Node(alias); !ok {
			return false
		}
	}
	return true
}

// Size returns the number of entries in this map. Contrast with Max.
func (m *NodeAliasMap) Size() int {
	if m == nil {
		return 0
	}

	return len(m.entries)
}

// Max returns the largest node alias in this map, -1 otherwise. Contrast with Size.
func (m *NodeAliasMap) Max() NodeAlias {
	return m.maxAlias
}
