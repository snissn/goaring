// SPDX-License-Identifier: Apache-2.0

package goaring

import (
	"math"
	"strings"
	"sync"
	"unsafe"
)

// memory holds the data of a Bitmap's containers, all in one chunk, so that an
// entry can say where its container is with an offset. The chunk is not cleared,
// because every kernel writes its whole result, and clearing 8 KiB costs about
// as much as computing it.
//
// A container's final size is known only once it is computed, so callers grab
// room for the worst case and then keep what they used.
//
// It has numbers of 32 bits, which is enough for the 512 MiB that all bitsets
// take, and a single pointer. That keeps a Bitmap small, and quick to allocate.
type memory struct {
	chunk  unsafe.Pointer
	size   uint32 // bytes in chunk
	off    uint32 // bytes of chunk in use
	gaps   uint32 // bytes of those that were skipped to align bitsets
	opened bool   // chunk belongs to the caller of Open and is only to be read
}

func newMemory(chunk []byte) memory {
	return memory{chunk: unsafe.Pointer(unsafe.SliceData(chunk)), size: uint32(len(chunk))}
}

// used returns the bytes in use.
func (m *memory) used() []byte { return unsafe.Slice((*byte)(m.chunk), m.off) }

// free returns the bytes not in use.
func (m *memory) free() []byte { return unsafe.Slice((*byte)(m.next()), m.size-m.off) }

func (m *memory) next() unsafe.Pointer { return unsafe.Add(m.chunk, m.off) }

const (
	minChunk = 1 << 9

	dataAlign = 8
	// bitsAlign keeps a bitset's words from crossing cache lines.
	bitsAlign = 64
)

// grab returns room for size bytes. The next grab returns the same room unless
// keep is called first. It can move what the memory holds, so a container from
// here is to become an entry before the next one is computed.
func (m *memory) grab(size, align int) unsafe.Pointer {
	skip := uint64(-(uintptr(m.chunk) + uintptr(m.off)) & uintptr(align-1))
	if size < 0 || m.size == 0 || uint64(m.off)+skip+uint64(size) > uint64(m.size) {
		m.grow(size, align)
	} else {
		m.align(align)
	}
	return m.next()
}

func nextChunkSize(off, curSize uint32, size, align int, maxArchInt uint64) (int, bool) {
	limit := min(uint64(math.MaxUint32), maxArchInt)
	if size < 0 || align < 0 || uint64(off) > limit || uint64(size) > limit-uint64(off) || uint64(align) > limit-uint64(off)-uint64(size) {
		return 0, false
	}
	need := uint64(off) + uint64(size) + uint64(align)
	doubled := min(uint64(curSize)*2, limit)
	return int(max(need, uint64(minChunk), doubled)), true
}

func (m *memory) grow(size, align int) {
	nextSize, ok := nextChunkSize(m.off, m.size, size, align, uint64(math.MaxInt))
	if !ok {
		panic("goaring: bitmap memory limit exceeded")
	}
	old := unsafe.Slice((*byte)(m.chunk), min(m.off, m.size))
	chunk := uncleared(nextSize)
	copy(chunk, old)
	m.chunk, m.size = unsafe.Pointer(unsafe.SliceData(chunk)), uint32(len(chunk))
	m.align(align)
}

func (m *memory) align(align int) {
	at := uintptr(m.chunk) + uintptr(m.off)
	skip := uint32(-at & uintptr(align-1))
	m.off += skip
	if align == bitsAlign {
		m.gaps += skip &^ (dataAlign - 1)
	}
}

// keep claims size bytes of the last grab.
func (m *memory) keep(size int) { m.off += uint32(size) }

func (m *memory) grabBits() *words { return (*words)(m.grab(bitsBytes, bitsAlign)) }

func (m *memory) grabArray(n int) []uint16 {
	return unsafe.Slice((*uint16)(m.grab(max(2*n, 1), dataAlign)), n)
}

// grabRuns returns room for n runs, and always enough for a bitset, so that
// storeRuns can change the layout in place. As much again is to spare after it.
func (m *memory) grabRuns(n int) []run {
	most := max(n, bitsBytes/4)
	return unsafe.Slice((*run)(m.grab(2*4*most, bitsAlign)), 2*most)[:n]
}

// spareRuns returns the spare half of the room that grabRuns returned.
func spareRuns(rs []run) []run { return rs[cap(rs)/2 : cap(rs)] }

// reset makes all of the memory available again, except for opened bytes, which
// it lets go.
func (m *memory) reset() {
	if m.opened {
		*m = memory{}
	}
	m.off, m.gaps = 0, 0
}

// entry returns the entry for c, whose data is in m.
func (m *memory) entry(c *container) entry {
	return entry{uint32(uintptr(c.data) - uintptr(m.chunk)), c.shape}
}

// uncleared returns n bytes of memory that has not been set to zero.
// strings.Builder is the supported way to get it. For a little memory that takes
// longer than clearing does.
func uncleared(n int) []byte {
	if n <= 1<<10 {
		return make([]byte, n)
	}
	var b strings.Builder
	b.Grow(n)
	b.WriteByte(0)
	return unsafe.Slice(unsafe.StringData(b.String()), n)
}

// set is the content of a Bitmap. Keys are increasing and match entries by
// position. No container is empty.
type set struct {
	index   unsafe.Pointer // room for keys, then for entries, or nil if there is none
	n, room uint32         // containers, and how many there is room for
	mem     memory
}

func (s *set) keys() []uint16   { return unsafe.Slice((*uint16)(s.index), s.n) }
func (s *set) entries() []entry { return unsafe.Slice((*entry)(s.entriesAt()), s.n) }

func (s *set) entriesAt() unsafe.Pointer {
	return unsafe.Add(s.index, uintptr(s.room+s.room&1)*unsafe.Sizeof(uint16(0)))
}

// extend adds n containers, for which there must be room, and returns their
// entries and keys, to be filled in.
func (s *set) extend(n int) ([]entry, []uint16) {
	from := s.n
	s.n += uint32(n)
	return s.entries()[from:], s.keys()[from:]
}

// at returns container i.
func (s *set) at(i int) container {
	if uint(i) >= uint(s.n) {
		panic("goaring: no such container")
	}
	e := (*entry)(unsafe.Add(s.entriesAt(), uintptr(i)*unsafe.Sizeof(entry{})))
	return container{unsafe.Add(s.mem.chunk, e.off), e.shape}
}

// add adds a container that is in s's memory, unless it is empty.
func (s *set) add(key uint16, c container) {
	if c.card != 0 {
		s.addEntry(key, s.mem.entry(&c))
	}
}

func (s *set) addEntry(key uint16, e entry) {
	if s.n == s.room {
		s.growIndex(2*int(s.room) + 1)
	}
	entries, keys := s.extend(1)
	entries[0], keys[0] = e, key
}

// addCopies adds copies of the containers of t from i up to j. Neighbours whose
// data is also next to each other, as it is in most sets, are copied together.
// There must be room in s's index.
func (s *set) addCopies(t *set, i, j int) {
	from := t.entries()
	entries, keys := s.extend(j - i)
	copy(entries, from[i:j])
	copy(keys, t.keys()[i:j])
	for i < j {
		first := from[i]
		size := first.size()
		end := i + 1
		for ; end < j; end++ {
			next := &from[end]
			at := int(next.off - first.off)
			// Encoded bytes have nothing between containers.
			if at != size && at != roundUp(size) || next.kind == bitsKind && first.kind != bitsKind {
				break
			}
			size = at + next.size()
		}
		align := dataAlign
		if first.kind == bitsKind {
			align = bitsAlign
		}
		to := s.mem.grab(size, align)
		copy(unsafe.Slice((*byte)(to), size), unsafe.Slice((*byte)(unsafe.Add(t.mem.chunk, first.off)), size))
		move(entries[:end-i], s.mem.off-first.off)
		entries = entries[end-i:]
		s.mem.keep(size)
		i = end
	}
}

// move adds by, which can stand for a negative number, to the offsets of entries.
func move(entries []entry, by uint32) {
	for i := range entries {
		entries[i].off += by
	}
}

// reset empties s and keeps its memory.
func (s *set) reset() {
	s.n = 0
	s.mem.reset()
}

// perContainer is what a container takes besides its data: an entry and a key.
const perContainer = int(unsafe.Sizeof(entry{}) + unsafe.Sizeof(uint16(0)))

// indexSize is the bytes of an index with room for n containers.
func indexSize(n int) int { return roundUp(perContainer*n + 2*(n&1)) }

// reserve makes room for n containers in s, which is empty.
func (s *set) reserve(n int) {
	if int(s.room) < n {
		s.useRoom(uncleared(indexSize(n)), n)
	}
}

func (s *set) growIndex(n int) {
	entries, keys := s.entries(), s.keys()
	s.useRoom(uncleared(indexSize(n)), n)
	copy(s.entries(), entries)
	copy(s.keys(), keys)
}

// useRoom takes room for n containers from the end of room, which is aligned for
// an entry, and returns what is before it.
func (s *set) useRoom(room []byte, n int) []byte {
	if n == 0 {
		return room
	}
	at := len(room) - indexSize(n)
	s.index, s.room = unsafe.Pointer(&room[at]), uint32(n)
	return room[:at:at]
}

// dataSize is the bytes needed to hold the containers' data together.
func (s *set) dataSize() int {
	n := 0
	for _, e := range s.entries() {
		n += roundUp(e.size())
	}
	return n
}

func roundUp(n int) int { return (n + dataAlign - 1) &^ (dataAlign - 1) }

// copyFrom makes s a copy of t in s's own memory, allocating exactly what is
// needed if s has none.
func (s *set) copyFrom(t *set) {
	s.reset()
	if t.n > 0 {
		s.reserve(int(t.n))
		s.fill(t, t.copySize())
	}
}

// copySize is the memory that fill needs for a copy of s's data.
func (s *set) copySize() int {
	if s.compact() {
		return roundUp(int(s.mem.off))
	}
	return s.dataSize()
}

// compact reports whether so little of s's memory is unused gaps that copying it
// whole is best.
func (s *set) compact() bool { return !s.mem.opened && s.mem.gaps <= s.mem.off/64 }

// fill makes s, which is empty and has room for the containers, a copy of t,
// where size is t.copySize().
func (s *set) fill(t *set, size int) {
	entries, keys := s.extend(int(t.n))
	copy(entries, t.entries())
	copy(keys, t.keys())
	if int(s.mem.size) < size {
		s.mem = newMemory(uncleared(size))
	}
	if t.compact() {
		// Offsets stay the same. So does the alignment of bitsets, because a chunk
		// with room for one starts on a cache line.
		copy(s.mem.free(), t.mem.used())
		s.mem.off, s.mem.gaps = t.mem.off, t.mem.gaps
		return
	}
	s.gather(t.mem.chunk, size)
}

// gather copies the containers' data, which has the given size, from where their
// offsets count from now to s's own memory, which is empty and has room for it.
// Bitsets go first, which keeps them all aligned.
func (s *set) gather(from unsafe.Pointer, size int) {
	if int(s.mem.size) >= size+bitsAlign {
		s.mem.align(bitsAlign)
	}
	for _, bitsets := range [2]bool{true, false} {
		entries := s.entries()
		for i := range entries {
			if e := &entries[i]; (e.kind == bitsKind) == bitsets {
				n := e.size()
				copy(s.mem.free(), unsafe.Slice((*byte)(unsafe.Add(from, e.off)), n))
				e.off = s.mem.off
				s.mem.keep(roundUp(n))
			}
		}
	}
}

const (
	// maxScratchMemBytes caps the chunk bytes retained by the scratch pool.
	// 4 MiB covers 512 dense 8 KiB bitset containers with no extra allocations.
	maxScratchMemBytes = 4 << 20
	// maxScratchIndexRoom caps the container index slots retained by the scratch pool.
	// 16,384 containers is 224 KiB for the index header.
	maxScratchIndexRoom = 1 << 14
)

// scratch holds sets for results that cannot be written straight to their
// destination: new Bitmaps, whose size is not known yet, and destinations that
// are also operands.
var scratch = sync.Pool{New: func() any { return new(set) }}

// begin returns an empty set to write a result to. direct says that dst is not
// nil and not an operand, so the result can go straight there.
func begin(dst *Bitmap, direct bool) *set {
	if direct {
		dst.set.reset()
		return &dst.set
	}
	return scratch.Get().(*set)
}

// release gives back a set from begin. It is reset first so that the pool does
// not hold on to opened bytes, and oversized sets are left for the collector.
func release(s *set) {
	s.reset()
	if s.mem.size > maxScratchMemBytes || s.room > maxScratchIndexRoom {
		return
	}
	scratch.Put(s)
}

// tradeRoom is the unused memory that a destination may get in a trade, besides
// four times what it needs.
const tradeRoom = 1 << 18

// finish moves a result from begin to dst, or to a new Bitmap if dst is nil.
func finish(dst *Bitmap, s *set) *Bitmap {
	switch {
	case dst == nil:
		dst = newCopy(s)
	case s == &dst.set:
		return dst
	case int(s.mem.size) > 4*s.dataSize()+tradeRoom:
		// Trading memory would leave dst holding far more than it needs.
		dst.set.copyFrom(s)
	default:
		dst.swap(s)
	}
	release(s)
	return dst
}

// newCopy returns a new Bitmap with a copy of s.
func newCopy(s *set) *Bitmap {
	if s.n == 0 {
		return new(Bitmap)
	}
	size := s.copySize()
	b := newBitmap(int(s.n), size)
	b.fill(s, size)
	return b
}

// Most results are small, and then allocating them takes longer than computing
// them. So a new Bitmap that needs little room has it in its own allocation.
type (
	bitmap2 struct {
		Bitmap
		room [2]uint64
	}
	bitmap4 struct {
		Bitmap
		room [4]uint64
	}
	bitmap6 struct {
		Bitmap
		room [6]uint64
	}
	bitmap10 struct {
		Bitmap
		room [10]uint64
	}
	bitmap14 struct {
		Bitmap
		room [14]uint64
	}
	bitmap20 struct {
		Bitmap
		room [20]uint64
	}
	bitmap30 struct {
		Bitmap
		room [30]uint64
	}
	bitmap42 struct {
		Bitmap
		room [42]uint64
	}
)

// aloneFrom is the size from which data is in an allocation of its own, without the index.
// A set can lose its data and keep its index, or the other way round, and then the one
// keeps the memory of both. Below this size that is too little to matter.
const aloneFrom = bitsBytes

// allocate gives s, which has no memory, room for n containers and size bytes of data.
func (s *set) allocate(n, size int) {
	size = roundUp(size)
	if size < aloneFrom {
		s.mem = newMemory(s.useRoom(uncleared(size+indexSize(n)), n))
		return
	}
	s.reserve(n)
	s.mem = newMemory(uncleared(size))
}

// newBitmap returns an empty Bitmap with room for n containers and size bytes of
// data.
func newBitmap(n, size int) *Bitmap {
	need := roundUp(size) + indexSize(n)
	var b *Bitmap
	var room []uint64
	switch {
	case need <= 2*8:
		r := new(bitmap2)
		b, room = &r.Bitmap, r.room[:]
	case need <= 4*8:
		r := new(bitmap4)
		b, room = &r.Bitmap, r.room[:]
	case need <= 6*8:
		r := new(bitmap6)
		b, room = &r.Bitmap, r.room[:]
	case need <= 10*8:
		r := new(bitmap10)
		b, room = &r.Bitmap, r.room[:]
	case need <= 14*8:
		r := new(bitmap14)
		b, room = &r.Bitmap, r.room[:]
	case need <= 20*8:
		r := new(bitmap20)
		b, room = &r.Bitmap, r.room[:]
	case need <= 30*8:
		r := new(bitmap30)
		b, room = &r.Bitmap, r.room[:]
	case need <= 42*8:
		r := new(bitmap42)
		b, room = &r.Bitmap, r.room[:]
	default:
		b = new(Bitmap)
		b.allocate(n, size)
		return b
	}
	b.allocated = uint32(unsafe.Sizeof(*b)) + uint32(8*len(room))
	b.mem = newMemory(b.useRoom(unsafe.Slice((*byte)(unsafe.Pointer(&room[0])), 8*len(room)), n))
	return b
}

// owns reports whether p points into b's own allocation.
func (b *Bitmap) owns(p unsafe.Pointer) bool {
	return uintptr(p)-uintptr(unsafe.Pointer(b)) < uintptr(b.allocated)
}

// swap trades b's content and memory for s's. Room in b's own allocation stays
// behind unused, because through it s would keep all of b reachable.
func (b *Bitmap) swap(s *set) {
	b.set, *s = *s, b.set
	if b.owns(s.index) || b.owns(s.mem.chunk) {
		*s = set{}
	}
}
