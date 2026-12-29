// SPDX-License-Identifier: Apache-2.0

// Package goaring64 implements compressed sets of uint64 values as Roaring bitmaps. It
// is package goaring for larger values, and works the same way: operations take their
// destination first, other operands are never written to, and a Builder makes changes.
//
//	hits := goaring64.And(nil, a, b) // a new Bitmap
//	goaring64.And(&tmp, a, b)        // no allocation once tmp is large enough
//	goaring64.And(hits, hits, c)     // in place; c is not changed
//
// Its files are in the portable 64-bit format, which the C, Java and other Go
// implementations share.
//
// # Spans
//
// Package goaring has ranges, from lo up to but not including hi. The end of a range
// that holds the largest uint64 would not be a uint64, so this package has spans
// instead. A span includes both its first and its last value.
//
// # Memory
//
// Values with the same upper half are together in one goaring.Bitmap, of about 100
// bytes and more. That suits IDs that share their upper bits, such as those that start
// with a time or the number of a shard. Values spread evenly over all of uint64, such
// as hashes, hardly ever share them, and take less memory in a sorted slice.
//
// AppendSorted writes sorted values straight to their encoding, without a Bitmap.
//
// # Concurrency
//
// The package starts no goroutines. Any number of goroutines may read the same Bitmap at
// once, without locks, as long as none of them writes to it by using it as a destination
// or decoding into it. Each goroutine needs its own destinations, Builders and Cursors.
//
// In a single goroutine too, a Bitmap must not be written to during a loop over its values
// or spans.
package goaring64

import (
	"slices"
	"strconv"
	"unsafe"

	"github.com/jpg/goaring"
)

// Bitmap is a set of uint64 values. The zero value is the empty set.
//
// Do not copy a Bitmap after using it. Use a pointer, or Clone.
//
// A Bitmap is encoded in the binary Roaring format alone. To encoding/json it is an empty
// object, so give that the values.
type Bitmap struct {
	_ noCopy

	// parts[i] has the lower halves of the values with the upper half keys[i]. The keys
	// increase, and no part is empty.
	keys  []uint32
	parts []*goaring.Bitmap

	// Bitmaps from before that hold nothing of the set, only memory for later results.
	spare []*goaring.Bitmap

	opened bool // some part may read bytes that it was opened on
}

// noCopy makes go vet report copies.
type noCopy struct{}

func (*noCopy) Lock()   {}
func (*noCopy) Unlock() {}

func split(v uint64) (key, low uint32) { return uint32(v >> 32), uint32(v) }

func join(key, low uint32) uint64 { return uint64(key)<<32 | uint64(low) }

// Count returns the number of values. It adds up those of every container, one for each
// block of 65,536 values that has any. IsEmpty is faster than comparing it to 0.
func (b *Bitmap) Count() uint64 {
	n := uint64(0)
	for _, p := range b.parts {
		n += p.Count()
	}
	return n
}

// IsEmpty reports whether b has no values.
func (b *Bitmap) IsEmpty() bool { return len(b.keys) == 0 }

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
		text = strconv.AppendUint(text, v, 10)
		shown++
	}
	return string(append(text, '}'))
}

// Contains reports whether v is in b.
func (b *Bitmap) Contains(v uint64) bool {
	key, low := split(v)
	i, ok := slices.BinarySearch(b.keys, key)
	return ok && b.parts[i].Contains(low)
}

// Min returns the smallest value, or false if b is empty.
func (b *Bitmap) Min() (uint64, bool) {
	if b.IsEmpty() {
		return 0, false
	}
	low, _ := b.parts[0].Min()
	return join(b.keys[0], low), true
}

// Max returns the largest value, or false if b is empty.
func (b *Bitmap) Max() (uint64, bool) {
	if b.IsEmpty() {
		return 0, false
	}
	i := len(b.keys) - 1
	low, _ := b.parts[i].Max()
	return join(b.keys[i], low), true
}

// Rank returns how many values are less than v. For a value in b that is its
// position, so Select(Rank(v)) returns v. It adds up the containers before v, so for many
// values in order the Pos of a Cursor is faster.
func (b *Bitmap) Rank(v uint64) uint64 {
	key, low := split(v)
	n := uint64(0)
	for i, k := range b.keys {
		if k >= key {
			if k == key {
				n += b.parts[i].Rank(low)
			}
			break
		}
		n += b.parts[i].Count()
	}
	return n
}

// Select returns the value at position i, counting from 0 for the smallest. It
// returns false if b has no more than i values.
func (b *Bitmap) Select(i uint64) (uint64, bool) {
	for j, p := range b.parts {
		if n := p.Count(); i >= n {
			i -= n
			continue
		}
		low, _ := p.Select(i)
		return join(b.keys[j], low), true
	}
	return 0, false
}

// Clone returns a copy that shares no memory with b, nor with the bytes b was opened
// on. Each container of the copy has its smallest layout. Set operations do not always
// choose that, so the clone of a result mostly takes less memory, and less room in a file.
// A nil Bitmap clones to a new empty Bitmap.
func (b *Bitmap) Clone() *Bitmap {
	if b == nil {
		return new(Bitmap)
	}
	c := &Bitmap{keys: slices.Clone(b.keys), parts: make([]*goaring.Bitmap, len(b.parts))}
	for i, p := range b.parts {
		c.parts[i] = p.Clone()
	}
	return c
}

// MemSize returns the bytes of memory that b holds. That does not include bytes b was
// opened on.
func (b *Bitmap) MemSize() int {
	const pointer = int(unsafe.Sizeof(uintptr(0)))
	n := int(unsafe.Sizeof(*b)) + 4*cap(b.keys) + pointer*(cap(b.parts)+cap(b.spare))
	for _, p := range b.parts {
		n += p.MemSize()
	}
	for _, p := range b.spare {
		n += p.MemSize()
	}
	return n
}
