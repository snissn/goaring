// SPDX-License-Identifier: Apache-2.0

package goaring64

import (
	"slices"

	"github.com/jpg/goaring"
)

// Builder is a set of uint64 values that can be changed one value or one span at a time.
// Bitmap turns it into a Bitmap, which can be written and combined with others. If the
// values are all at hand, Of and FromSorted are faster.
//
// The zero value is the empty set. A Builder is not safe for concurrent use, and must not
// be copied after using it.
type Builder struct {
	_ noCopy

	parts map[uint32]*part
	count uint64

	// The part that was used last, because the next value is often in it too, or nil.
	last    *part
	lastKey uint32

	lows []uint32           // for AddMany
	free []*goaring.Builder // empty, from before Reset
}

// part has the lower halves of the values with one upper half. A goaring.Builder takes
// half a KiB, and 3 KiB more if the values are far apart, so the first ones are in a
// sorted slice.
type part struct {
	few []uint32
	set *goaring.Builder // if not nil, has the values instead of few
}

// fewValues is the most values in the slice of a part.
const fewValues = 64

// NewBuilder returns a Builder that starts with the values of b. It copies them, so b can
// be used for anything afterwards. If b is nil, it returns an empty Builder.
func NewBuilder(b *Bitmap) *Builder {
	if b == nil {
		return new(Builder)
	}
	d := &Builder{parts: make(map[uint32]*part, len(b.keys)), count: b.Count()}
	for i, key := range b.keys {
		p := new(part)
		if n := b.parts[i].Count(); n <= fewValues {
			p.few = make([]uint32, n)
			c := b.parts[i].Cursor()
			c.Fill(p.few)
		} else {
			p.set = goaring.NewBuilder(b.parts[i])
		}
		d.parts[key] = p
	}
	return d
}

// find returns the part for key, or nil.
func (d *Builder) find(key uint32) *part {
	if d.last != nil && d.lastKey == key {
		return d.last
	}
	p := d.parts[key]
	if p != nil {
		d.last, d.lastKey = p, key
	}
	return p
}

// at returns the part for key, which may be a new one.
func (d *Builder) at(key uint32) *part {
	if p := d.find(key); p != nil {
		return p
	}
	if d.parts == nil {
		d.parts = make(map[uint32]*part)
	}
	p := new(part)
	d.parts[key] = p
	d.last, d.lastKey = p, key
	return p
}

// builder returns the goaring.Builder of p, which has the values from then on.
func (p *part) builder(d *Builder) *goaring.Builder {
	if p.set == nil {
		if n := len(d.free); n > 0 {
			p.set, d.free = d.free[n-1], d.free[:n-1]
		} else {
			p.set = new(goaring.Builder)
		}
		p.set.AddMany(p.few)
		p.few = nil
	}
	return p.set
}

func (p *part) count() uint64 {
	if p.set != nil {
		return p.set.Count()
	}
	return uint64(len(p.few))
}

// Count returns the number of values.
func (d *Builder) Count() uint64 { return d.count }

// Contains reports whether v is in the set.
func (d *Builder) Contains(v uint64) bool {
	key, low := split(v)
	p := d.find(key)
	if p == nil {
		return false
	}
	if p.set != nil {
		return p.set.Contains(low)
	}
	_, ok := slices.BinarySearch(p.few, low)
	return ok
}

// AndCount returns the number of values that are both in the Builder and in b. With that
// and Count, the numbers of the other combinations follow as for two Bitmaps.
func (d *Builder) AndCount(b *Bitmap) uint64 {
	n := uint64(0)
	d.common(b, func(p *part, x *goaring.Bitmap) bool {
		if p.set != nil {
			n += p.set.AndCount(x)
			return true
		}
		for _, v := range p.few {
			if x.Contains(v) {
				n++
			}
		}
		return true
	})
	return n
}

// Intersects reports whether the Builder and b share a value. It stops at the first.
func (d *Builder) Intersects(b *Bitmap) bool {
	return !d.common(b, func(p *part, x *goaring.Bitmap) bool {
		if p.set != nil {
			return !p.set.Intersects(x)
		}
		return !slices.ContainsFunc(p.few, x.Contains)
	})
}

// common calls f with the parts of each key that d and b share until f returns false. It
// reports whether every call returned true.
func (d *Builder) common(b *Bitmap, f func(p *part, x *goaring.Bitmap) bool) bool {
	if len(d.parts) < len(b.keys) {
		for key, p := range d.parts {
			if i, ok := slices.BinarySearch(b.keys, key); ok && !f(p, b.parts[i]) {
				return false
			}
		}
		return true
	}
	for i, key := range b.keys {
		if p := d.parts[key]; p != nil && !f(p, b.parts[i]) {
			return false
		}
	}
	return true
}

// Add adds v and reports whether it was missing. It is fastest if the values are in
// increasing order.
func (d *Builder) Add(v uint64) bool {
	key, low := split(v)
	added := d.at(key).add(d, low)
	if added {
		d.count++
	}
	return added
}

func (p *part) add(d *Builder, low uint32) bool {
	if p.set == nil {
		i, found := slices.BinarySearch(p.few, low)
		if found {
			return false
		}
		if len(p.few) < fewValues {
			p.few = slices.Insert(p.few, i, low)
			return true
		}
	}
	return p.builder(d).Add(low)
}

// Remove removes v and reports whether it was there.
func (d *Builder) Remove(v uint64) bool {
	key, low := split(v)
	p := d.find(key)
	if p == nil {
		return false
	}
	if p.set != nil {
		if !p.set.Remove(low) {
			return false
		}
	} else {
		i, found := slices.BinarySearch(p.few, low)
		if !found {
			return false
		}
		p.few = slices.Delete(p.few, i, i+1)
	}
	d.count--
	return true
}

// AddMany adds values, which can be in any order and can repeat. It is fastest if they
// are in order.
func (d *Builder) AddMany(values []uint64) {
	for i := 0; i < len(values); {
		key, _ := split(values[i])
		end := keyEnd(values, i)
		p := d.at(key)
		before := p.count()
		if end-i <= fewValues && p.set == nil {
			for ; i < end; i++ {
				p.add(d, uint32(values[i]))
			}
		} else {
			d.lows = d.lows[:0]
			for ; i < end; i++ {
				d.lows = append(d.lows, uint32(values[i]))
			}
			p.builder(d).AddMany(d.lows)
		}
		d.count += p.count() - before
	}
}

// AddSpan adds the values from first to last, both included. It takes about 3 MiB for
// every 1<<32 values, twice as much as FromSpan.
func (d *Builder) AddSpan(first, last uint64) {
	eachKey(first, last, func(key uint32, lo, hi uint64) {
		p := d.at(key)
		before := p.count()
		p.builder(d).AddRange(lo, hi)
		d.count += p.count() - before
	})
}

// RemoveSpan removes the values from first to last, both included.
func (d *Builder) RemoveSpan(first, last uint64) {
	remove := func(p *part, lo, hi uint64) {
		before := p.count()
		if p.set != nil {
			p.set.RemoveRange(lo, hi)
		} else {
			p.few = slices.DeleteFunc(p.few, func(v uint32) bool { return lo <= uint64(v) && uint64(v) < hi })
		}
		d.count -= before - p.count()
	}
	if first > last {
		return
	}
	firstKey, firstLow := split(first)
	lastKey, lastLow := split(last)
	if uint64(lastKey-firstKey) < uint64(len(d.parts)) {
		eachKey(first, last, func(key uint32, lo, hi uint64) {
			if p := d.find(key); p != nil {
				remove(p, lo, hi)
			}
		})
		return
	}
	// The span has more keys than there are parts.
	for key, p := range d.parts {
		if key < firstKey || key > lastKey {
			continue
		}
		lo, hi := uint64(0), uint64(1<<32)
		if key == firstKey {
			lo = uint64(firstLow)
		}
		if key == lastKey {
			hi = uint64(lastLow) + 1
		}
		remove(p, lo, hi)
	}
}

// Reset removes all values, and keeps the memory for the next ones.
func (d *Builder) Reset() {
	for _, p := range d.parts {
		if p.set != nil {
			p.set.Reset()
			d.free = append(d.free, p.set)
		}
	}
	clear(d.parts)
	d.last, d.count = nil, 0
}

// Bitmap writes the set to dst, or to a new Bitmap if dst is nil, and returns it. Every
// part of it gets its smallest layout. The Builder keeps its values and can go on being
// used; the Bitmap does not change with it.
func (d *Builder) Bitmap(dst *Bitmap) *Bitmap {
	keys := make([]uint32, 0, len(d.parts))
	for key, p := range d.parts {
		if p.count() > 0 {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	r := begin(dst, false)
	r.reserve(len(keys))
	for _, key := range keys {
		p := d.parts[key]
		if p.set != nil {
			r.add(key, p.set.Bitmap(r.take()))
			continue
		}
		// b takes the place of a spare Bitmap. Otherwise dst would have more of them each time.
		r.take()
		b, _ := goaring.FromSorted(p.few) // few is sorted
		r.keep(key, b)
	}
	return r.finish()
}
