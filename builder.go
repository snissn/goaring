// SPDX-License-Identifier: Apache-2.0

package goaring

import (
	"math/bits"
	"slices"
	"unsafe"
)

// Builder is a set of uint32 values that can be changed one value or one range at
// a time. Bitmap turns it into a Bitmap, which can be written and combined with
// others. If the values are all at hand, Of and FromSorted are faster.
//
// The zero value is the empty set. A Builder is not safe for concurrent use, and
// must not be copied after using it.
type Builder struct {
	_ noCopy

	// The parts are in no order. As long as there are few, fewKeys has their keys. After
	// that, places has the place in parts, plus 1, of the part for a key, or 0. Its two
	// levels are the halves of the key, so that finding or adding a part takes the same
	// short time for any number of them.
	parts   []part
	fewKeys [fewParts]uint16
	places  []*[1 << 8]uint32 // none, or 1<<8 of them
	count   uint64

	// The part that was used last, because the next value is often in it too. It is
	// only good if there are parts.
	last    int
	lastKey uint16

	// Memory from before Reset, and from parts that have changed their layout.
	freeBits   []*words
	freeArrays [14][]unsafe.Pointer // by the logarithm of their room

	// For grouping values by key.
	lows []uint16
	ends []int
}

// part is a container that can be changed, and may be empty. Bitsets are not turned
// back into arrays when they lose values, so that they do not go back and forth.
type part struct {
	container
	room   uint16 // elements that data has room for, in an array or runs
	shared bool   // data is in a larger allocation
}

// fewParts is up to how many parts looking at each key is about as fast as having places,
// which take 3 KiB at least.
const fewParts = 4

// firstRoom is the room of a new array, in values.
const firstRoom = 8

// NewBuilder returns a Builder that starts with the values of b. It copies them, so
// b can be used for anything afterwards. If b is nil, it returns an empty Builder.
func NewBuilder(b *Bitmap) *Builder {
	if b == nil {
		return new(Builder)
	}
	d := new(Builder)
	own := b.Clone() // the parts are in its memory
	d.parts = make([]part, 0, len(own.keys()))
	for i, key := range own.keys() {
		p := d.newPart(key)
		p.container = own.at(i)
		p.room, p.shared = p.len, true
	}
	d.count = b.Count()
	return d
}

// find returns the part for key, or nil.
func (d *Builder) find(key uint16) *part {
	if key == d.lastKey && len(d.parts) > 0 {
		return &d.parts[d.last]
	}
	return d.findOther(key)
}

// findOther is find for a key that is not that of the last part.
func (d *Builder) findOther(key uint16) *part {
	at := -1
	if i := int(key >> 8); i < len(d.places) {
		if page := d.places[i]; page != nil {
			at = int(page[key&0xff]) - 1
		}
	} else {
		for i, k := range d.fewKeys[:len(d.parts)] {
			if k == key {
				at = i // and no return, which a processor cannot predict
			}
		}
	}
	if at < 0 {
		return nil
	}
	d.last, d.lastKey = at, key
	return &d.parts[at]
}

// at returns the part for key, which may be a new one.
func (d *Builder) at(key uint16) *part {
	if p := d.find(key); p != nil {
		return p
	}
	return d.newPart(key)
}

func (d *Builder) newPart(key uint16) *part {
	i := len(d.parts)
	if len(d.places) == 0 && i == fewParts {
		d.places = make([]*[1 << 8]uint32, 1<<8)
		for j, k := range d.fewKeys {
			d.setPlace(k, j)
		}
	}
	if len(d.places) == 0 {
		d.fewKeys[i] = key
	} else {
		d.setPlace(key, i)
	}
	d.parts = append(d.parts, part{})
	d.last, d.lastKey = i, key
	return &d.parts[i]
}

// setPlace notes that part i is for key.
func (d *Builder) setPlace(key uint16, i int) {
	page := &d.places[key>>8]
	if *page == nil {
		*page = new([1 << 8]uint32)
	}
	(*page)[key&0xff] = uint32(i + 1)
}

// Count returns the number of values.
func (d *Builder) Count() uint64 { return d.count }

// Contains reports whether v is in the set.
func (d *Builder) Contains(v uint32) bool {
	key, low := split(v)
	p := d.find(key)
	return p != nil && p.contains(low)
}

// AndCount returns the number of values that are both in the Builder and in b. With that
// and Count, the numbers of the other combinations follow as for two Bitmaps.
func (d *Builder) AndCount(b *Bitmap) uint64 {
	n := uint64(0)
	d.common(b, func(x, y container) bool {
		n += uint64(x.andCount(y))
		return true
	})
	return n
}

// Intersects reports whether the Builder and b share a value. It stops at the first.
func (d *Builder) Intersects(b *Bitmap) bool {
	return !d.common(b, func(x, y container) bool { return !x.intersects(y) })
}

// common calls f with the containers of each key that d and b share until f returns
// false. It reports whether every call returned true.
func (d *Builder) common(b *Bitmap, f func(x, y container) bool) bool {
	keys := b.keys()
	if len(d.places) == 0 {
		for i, key := range d.fewKeys[:len(d.parts)] {
			at := seek(keys, 0, key)
			if at == len(keys) || keys[at] != key || d.parts[i].card == 0 {
				continue
			}
			if !f(d.parts[i].container, b.at(at)) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(keys); {
		page := d.places[keys[i]>>8]
		if page == nil { // so d has none of the 256 keys that start like this one
			i = seekEnd(keys, i, (int(keys[i]>>8)+1)<<8)
			continue
		}
		if at := page[keys[i]&0xff]; at > 0 {
			p := &d.parts[at-1]
			if p.card > 0 && !f(p.container, b.at(i)) {
				return false
			}
		}
		i++
	}
	return true
}

// Add adds v and reports whether it was missing. It is fastest if the values are
// in increasing order.
func (d *Builder) Add(v uint32) bool {
	key, low := split(v)
	added := d.at(key).add(d, low)
	d.count += uint64(b2i(added))
	return added
}

func (p *part) add(d *Builder, v uint16) bool {
	if p.kind == runsKind {
		if p.contains(v) {
			return false
		}
		if len(p.runs()) < fewRuns {
			p.addRange(d, int(v), int(v)+1)
			return true
		}
		p.expand(d, 1)
	}
	if p.kind == arrayKind {
		a := p.array()
		i := len(a)
		if i > 0 && a[i-1] >= v {
			if i = search(a, v); a[i] == v {
				return false
			}
		}
		if len(a) < arrayMax {
			p.insert(d, i, i, 1)[i] = v
			return true
		}
		p.toBits(d)
	}
	w := &p.bits()[v>>6]
	added := ^*w >> (v & 63) & 1
	*w |= 1 << (v & 63)
	p.card += int32(added)
	return added != 0
}

// Remove removes v and reports whether it was there.
func (d *Builder) Remove(v uint32) bool {
	key, low := split(v)
	p := d.find(key)
	if p == nil || !p.contains(low) {
		return false
	}
	p.removeRange(d, int(low), int(low)+1)
	d.count--
	return true
}

// AddMany adds values, which can be in any order and can repeat. It is fastest if
// they are in order.
func (d *Builder) AddMany(values []uint32) {
	if d.addScattered(values) {
		return
	}
	for len(values) > 0 {
		key, _ := split(values[0])
		n := 1
		for n < len(values) && values[n]>>16 == uint32(key) {
			n++
		}
		if n == 1 {
			d.Add(values[0])
		} else {
			addMany(d, key, values[:n])
		}
		values = values[n:]
	}
}

// addScattered adds the values if they jump between keys so much that it is worth
// grouping them first, and reports whether it did.
func (d *Builder) addScattered(values []uint32) bool {
	if len(values) < manyValues {
		return false
	}
	jumps := 0
	lowest, highest := values[0], values[0]
	for i, v := range values[1:] {
		jumps += b2i(v>>16 != values[i]>>16)
		lowest, highest = min(lowest, v), max(highest, v)
	}
	first := int(lowest >> 16)
	keys := int(highest>>16) - first + 1
	// Sorted values jump at most once for each key. With only a value or two for each,
	// grouping costs more than it saves.
	if jumps < 2*keys || jumps < len(values)/16 || 2*keys > len(values) {
		return false
	}
	lows, ends := resized(&d.lows, len(values)), resized(&d.ends, keys)
	clear(ends)
	dealOut(lows, ends, values, first)
	from := 0
	for i, end := range ends {
		if from < end {
			addMany(d, uint16(first+i), lows[from:end])
			from = end
		}
	}
	return true
}

// manyValues is from how many values on it is faster to go through a bitset than to
// insert them into an array one at a time.
const manyValues = 64

// addMany adds the lower halves of the values to the part for key.
func addMany[T uint16 | uint32](d *Builder, key uint16, values []T) {
	p := d.at(key)
	before := p.card
	addLows(d, p, values)
	d.count += uint64(p.card - before)
}

func addLows[T uint16 | uint32](d *Builder, p *part, values []T) {
	p.expand(d, len(values))
	if p.kind == arrayKind {
		if _, sorted := sortedRunCountGo(values); sorted && len(values) <= arrayMax-int(p.len) &&
			(p.len == 0 || p.array()[p.len-1] < uint16(values[0])) {
			i := int(p.len)
			dst := p.insert(d, i, i, len(values))[i:]
			for j, v := range values {
				dst[j] = uint16(v)
			}
			return
		}
		if len(values) < manyValues {
			for _, v := range values {
				p.add(d, uint16(v))
			}
			return
		}
		p.toBits(d)
	}
	w := p.bits()
	for _, v := range values {
		w[uint16(v)>>6] |= 1 << (v & 63)
	}
	p.card = int32(popcount(w[:]))
	if p.card <= arrayMax/2 {
		p.toArray(d)
	}
}

// AddRange adds the values from lo up to but not including hi. The bounds are as
// for FromRange.
func (d *Builder) AddRange(lo, hi uint64) {
	eachPart(lo, hi, func(key uint16, start, end int) {
		p := d.at(key)
		before := p.card
		p.addRange(d, start, end)
		d.count += uint64(p.card - before)
	})
}

// RemoveRange removes the values from lo up to but not including hi. The bounds are
// as for FromRange.
func (d *Builder) RemoveRange(lo, hi uint64) {
	eachPart(lo, hi, func(key uint16, start, end int) {
		if p := d.find(key); p != nil {
			before := p.card
			p.removeRange(d, start, end)
			d.count -= uint64(before - p.card)
		}
	})
}

// eachPart calls f with each key in [lo, hi) and the bounds of the lower halves.
func eachPart(lo, hi uint64, f func(key uint16, start, end int)) {
	for hi = min(hi, maxValues); lo < hi; {
		end := min(hi, (lo>>16+1)<<16)
		start := int(lo & 0xffff)
		f(uint16(lo>>16), start, start+int(end-lo))
		lo = end
	}
}

func (p *part) addRange(d *Builder, start, end int) {
	n := end - start
	if p.card == 0 || n == containerSpan {
		p.release(d)
		*p = part{}
		p.kind = runsKind
		p.appendRun(d, start, end)
		return
	}
	if p.kind == runsKind {
		// Ranges mostly come in order. The last run can grow, or be followed.
		rs := p.runs()
		last := &rs[len(rs)-1]
		switch {
		case start >= last.start() && start <= last.end():
			if end > last.end() {
				p.card += int32(end - last.end())
				*last = newRun(last.start(), end)
			}
			return
		case start > last.end() && len(rs) < bitsBytes/4:
			p.appendRun(d, start, end)
			return
		case len(rs) < fewRuns:
			p.combineRuns(d, opOr, start, end)
			return
		}
		p.expand(d, n)
	}
	if p.kind == arrayKind {
		a := p.array()
		i := search(a, uint16(start))
		j := i + search(a[i:], uint16(end-1))
		if j < len(a) && int(a[j]) == end-1 {
			j++
		}
		if len(a)-(j-i)+n <= arrayMax {
			for k, dst := 0, p.insert(d, i, j, n)[i:i+n]; k < n; k++ {
				dst[k] = uint16(start + k)
			}
			return
		}
		p.toBits(d)
	}
	w := p.bits()
	p.card += int32(n - countRange(w, start, end))
	setRange(w, start, end)
}

func (p *part) removeRange(d *Builder, start, end int) {
	if p.kind == runsKind {
		if len(p.runs()) < fewRuns {
			p.combineRuns(d, opAndNot, start, end)
			return
		}
		p.expand(d, 0)
	}
	if p.kind == arrayKind {
		a := p.array()
		i := search(a, uint16(start))
		j := i + search(a[i:], uint16(end-1))
		if j < len(a) && int(a[j]) == end-1 {
			j++
		}
		p.insert(d, i, j, 0)
		return
	}
	w := p.bits()
	p.card -= int32(countRange(w, start, end))
	clearRange(w, start, end)
}

// insert replaces the values from i to j of an array by n others, which the caller
// has to write, and returns the array. It has at most arrayMax values.
func (p *part) insert(d *Builder, i, j, n int) []uint16 {
	old := p.array()
	size := len(old) - (j - i) + n
	if size > int(p.room) {
		q := d.newArray(max(size, min(2*int(p.room), arrayMax)))
		copy(unsafe.Slice((*uint16)(q.data), q.room), old)
		p.release(d)
		*p = q
	}
	a := unsafe.Slice((*uint16)(p.data), max(size, len(old)))
	copy(a[i+n:], a[j:len(old)])
	p.len, p.card = uint16(size), int32(size)
	return a[:size]
}

// fewRuns is up to how many runs a part keeps its layout after a change that is not
// at the end. Beyond that, it soon pays to have a bitset or an array.
const fewRuns = 64

// combineRuns makes p the result of o, which is opOr or opAndNot, for its runs and
// one from start to end.
func (p *part) combineRuns(d *Builder, o op, start, end int) {
	q := d.newArray(2 * (int(p.len) + 2))
	q.room /= 2
	dst, other := unsafe.Slice((*run)(q.data), q.room), []run{newRun(start, end)}
	var n, card int
	if o == opOr {
		n, card = unionRuns(dst, p.runs(), other)
	} else {
		n, card = subtractRuns(dst, p.runs(), other)
	}
	p.release(d)
	q.shape = shape{int32(card), uint16(n), runsKind}
	*p = q
}

func (p *part) appendRun(d *Builder, start, end int) {
	if p.len == p.room {
		// Runs are twice as large as the values of an array.
		q := d.newArray(max(2, 4*int(p.room)))
		copy(unsafe.Slice((*uint16)(q.data), q.room), unsafe.Slice((*uint16)(p.data), 2*int(p.len)))
		q.shape = p.shape
		q.room /= 2
		p.release(d)
		*p = q
	}
	p.len++
	p.card += int32(end - start)
	p.runs()[p.len-1] = newRun(start, end)
}

// expand turns runs into the layout for their values and n more.
func (p *part) expand(d *Builder, n int) {
	if p.kind != runsKind {
		return
	}
	if int(p.card)+n > arrayMax {
		p.toBits(d)
		return
	}
	q := d.newArray(int(p.card) + n + 1) // runsToArray writes one past the end
	q.len, q.card = uint16(p.card), p.card
	runsToArray(unsafe.Slice((*uint16)(q.data), q.room), p.runs())
	p.release(d)
	*p = q
}

func (p *part) toBits(d *Builder) {
	var w *words
	if n := len(d.freeBits); n > 0 {
		w = d.freeBits[n-1]
		d.freeBits = d.freeBits[:n-1]
		*w = words{}
	} else {
		w = new(words)
	}
	if p.card > 0 {
		p.addTo(w)
	}
	p.release(d)
	*p = part{container: container{unsafe.Pointer(w), shape{p.card, bitsWords, bitsKind}}}
}

// toArray turns a bitset with at most arrayMax values into an array.
func (p *part) toArray(d *Builder) {
	q := d.newArray(int(p.card))
	q.len, q.card = uint16(p.card), p.card
	extract(q.array(), p.bits())
	p.release(d)
	*p = q
}

// newArray returns an empty array with room for at least n values. The room is a
// power of two, so that freed arrays fit where the like is needed again.
func (d *Builder) newArray(n int) part {
	log := bits.Len(uint(max(n, firstRoom) - 1))
	room := uint16(1 << log)
	if free := d.freeArrays[log]; len(free) > 0 {
		d.freeArrays[log] = free[:len(free)-1]
		return part{container: container{data: free[len(free)-1]}, room: room}
	}
	data := unsafe.Pointer(unsafe.SliceData(make([]uint16, room)))
	return part{container: container{data: data}, room: room}
}

// release keeps the memory of p for another part. What p has is no good after that.
func (p *part) release(d *Builder) {
	if p.shared {
		return
	}
	if p.kind == bitsKind {
		d.freeBits = append(d.freeBits, p.bits())
		return
	}
	room := int(p.room)
	if p.kind == runsKind {
		room *= 2
	}
	if room > 0 {
		log := bits.TrailingZeros(uint(room))
		d.freeArrays[log] = append(d.freeArrays[log], p.data)
	}
}

// Reset removes all values, and keeps the memory for the next ones.
func (d *Builder) Reset() {
	for i := range d.parts {
		d.parts[i].release(d)
	}
	clear(d.parts)
	d.parts = d.parts[:0]
	for _, page := range d.places {
		if page != nil {
			clear(page[:])
		}
	}
	d.count = 0
}

// Bitmap writes the set to dst, or to a new Bitmap if dst is nil, and returns it.
// Every container gets its smallest layout. The Builder keeps its values and can go
// on being used; the Bitmap does not change with it.
func (d *Builder) Bitmap(dst *Bitmap) *Bitmap {
	s := begin(dst, dst != nil)
	s.reserve(len(d.parts))
	if len(d.places) == 0 {
		sorted := d.fewKeys
		slices.Sort(sorted[:len(d.parts)])
		for _, key := range sorted[:len(d.parts)] {
			s.addPart(key, d.find(key))
		}
	}
	for i, page := range d.places {
		if page == nil {
			continue
		}
		for j, place := range page {
			if place > 0 {
				s.addPart(uint16(i<<8|j), &d.parts[place-1])
			}
		}
	}
	return finish(dst, s)
}

// addPart adds a copy of p, in the smallest layout, unless it is empty.
func (s *set) addPart(key uint16, p *part) {
	switch {
	case p.card == 0:
	case p.kind == bitsKind:
		w := s.mem.grabBits()
		*w = *p.bits()
		s.add(key, s.mem.storeBitsSmallest(w, int(p.card)))
	default:
		s.add(key, s.mem.storeSmallest(&p.container))
	}
}
