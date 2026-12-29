// SPDX-License-Identifier: Apache-2.0

// Package goaring implements compressed sets of uint32 values as Roaring
// bitmaps. It reads and writes the portable Roaring format, so its files can be
// shared with the C, Java, Rust and other Go implementations.
//
// Set operations take their destination first. Pass nil for a new Bitmap, or a
// Bitmap you own to reuse its memory, much as with append:
//
//	hits := goaring.And(nil, a, b)     // a new Bitmap
//	goaring.And(&tmp, a, b)            // no allocation once tmp is large enough
//	goaring.And(hits, hits, c)         // in place; c is not changed
//	n := goaring.AndCount(hits, facet) // no result is built
//
// The destination is returned, and can be one of the operands. The other operands are
// never written to, and the result shares no memory with them.
//
// Nothing else changes a Bitmap, apart from the methods that decode into one. To add
// and remove values one at a time, use a Builder, which gives a Bitmap at the end.
//
// # Files
//
// Open reads a set where its bytes lie, which suits an index that is in memory or
// mapped. It gives an error if they are not a valid set. OpenPrefix and Decode
// read sets that follow each other. To write many sets, append them to one buffer with
// AppendBinary, which is much faster than new memory for each. If their values are
// sorted, AppendSorted does that without a Bitmap, which is faster still.
//
// # Concurrency
//
// The package starts no goroutines. Any number of goroutines may read the same
// Bitmap at once, without locks, as long as none of them writes to it by using
// it as a destination or decoding into it. Each goroutine needs its own
// destinations, Builders and Cursors.
//
// In a single goroutine too, a Bitmap must not be written to during a loop over its
// values or ranges.
package goaring

import (
	"strconv"
	"unsafe"
)

// Bitmap is a set of uint32 values. The zero value is the empty set.
//
// Do not copy a Bitmap after using it. Use a pointer, or Clone.
//
// A Bitmap is encoded in the binary Roaring format alone. To encoding/json it is an
// empty object, so give that the values.
type Bitmap struct {
	_ noCopy
	set
	allocated uint32 // size of the allocation that b is the start of, if larger than b
}

// noCopy makes go vet report copies.
type noCopy struct{}

func (*noCopy) Lock()   {}
func (*noCopy) Unlock() {}

func split(v uint32) (key, low uint16) { return uint16(v >> 16), uint16(v) }

func join(key, low uint16) uint32 { return uint32(key)<<16 | uint32(low) }

// Count returns the number of values. It adds up those of every container, one for each
// block of 65,536 values that has any. IsEmpty is faster than comparing it to 0.
func (b *Bitmap) Count() uint64 {
	n := uint64(0)
	for _, e := range b.entries() {
		n += uint64(e.card)
	}
	return n
}

// IsEmpty reports whether b has no values.
func (b *Bitmap) IsEmpty() bool { return b.n == 0 }

// stringValues is how many values String shows.
const stringValues = 100

// String returns the values for people to read, such as {1,2,5}. Of a large set it shows
// the first 100, and how many more there are. The format may change.
func (b *Bitmap) String() string {
	text := []byte{'{'}
	shown := uint64(0)
	for v := range b.All() {
		if shown > 0 {
			text = append(text, ',')
		}
		if shown == stringValues {
			text = append(text, "... and "...)
			text = strconv.AppendUint(text, b.Count()-shown, 10)
			text = append(text, " more"...)
			break
		}
		text = strconv.AppendUint(text, uint64(v), 10)
		shown++
	}
	return string(append(text, '}'))
}

// Contains reports whether v is in b.
func (b *Bitmap) Contains(v uint32) bool {
	key, low := split(v)
	if b.n == 0 {
		return false
	}
	keys := (*[containerSpan]uint16)(b.index)[:b.n:b.n]
	// Keys mostly follow each other, and then this is the only possible place. A key
	// before the first is taken for a high one here.
	i := int(key - keys[0])
	if i >= len(keys) || keys[i] != key {
		if span := int(keys[len(keys)-1] - keys[0]); i > span || span < len(keys) {
			return false
		}
		if i = placeKey(keys, key); i < 0 {
			return false
		}
	}
	c := b.at(i)
	switch c.kind {
	case arrayKind:
		return has(c.array(), low)
	case bitsKind:
		return c.bits()[low>>6]>>(low&63)&1 != 0
	default:
		return inRuns(c.runs(), low)
	}
}

// Min returns the smallest value, or false if b is empty.
func (b *Bitmap) Min() (uint32, bool) {
	if b.IsEmpty() {
		return 0, false
	}
	c := b.at(0)
	return join(b.keys()[0], c.min()), true
}

// Max returns the largest value, or false if b is empty.
func (b *Bitmap) Max() (uint32, bool) {
	if b.IsEmpty() {
		return 0, false
	}
	i := len(b.keys()) - 1
	c := b.at(i)
	return join(b.keys()[i], c.max()), true
}

// Rank returns how many values are less than v. For a value in b that is its
// position, so Select(Rank(v)) returns v. It adds up the containers before v, so for
// many values in order the Pos of a Cursor is faster.
func (b *Bitmap) Rank(v uint32) uint64 {
	key, low := split(v)
	n := uint64(0)
	entries := b.entries()
	for i, k := range b.keys() {
		if k >= key {
			if k == key {
				c := b.at(i)
				n += uint64(c.rank(low))
			}
			break
		}
		n += uint64(entries[i].card)
	}
	return n
}

// Select returns the value at position i, counting from 0 for the smallest. It
// returns false if b has no more than i values.
func (b *Bitmap) Select(i uint64) (uint32, bool) {
	for j, e := range b.entries() {
		if n := uint64(e.card); i >= n {
			i -= n
			continue
		}
		c := b.at(j)
		return join(b.keys()[j], c.selectAt(int(i))), true
	}
	return 0, false
}

// Clone returns a copy that shares no memory with b, nor with the bytes b was
// opened on. Each container of the copy has its smallest layout. Set operations do
// not always choose that, so the clone of a result mostly takes less memory, and
// less room in a file. A nil Bitmap clones to a new empty Bitmap.
func (b *Bitmap) Clone() *Bitmap {
	if b == nil {
		return new(Bitmap)
	}
	s := begin(nil, false)
	s.reserve(len(b.keys()))
	for i, k := range b.keys() {
		c := b.at(i)
		s.add(k, s.mem.storeSmallest(&c))
	}
	return finish(nil, s)
}

// MemSize returns the bytes of memory that b holds. That does not include bytes
// b was opened on.
func (b *Bitmap) MemSize() int {
	n := max(int(unsafe.Sizeof(*b)), int(b.allocated))
	if !b.owns(b.index) {
		n += indexSize(int(b.room))
	}
	if !b.mem.opened && !b.owns(b.mem.chunk) {
		n += int(b.mem.size)
	}
	return n
}
