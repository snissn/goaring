// SPDX-License-Identifier: Apache-2.0

package goaring

import (
	"runtime"
	"runtime/debug"
	"testing"
	"unsafe"
)

func testDenseAndMixedFixture(t testing.TB, bitsets, arrays int) *Bitmap {
	t.Helper()
	const perBitset = arrayMax + 100 // safely above arrayMax and non-contiguous so it stays a bitset
	vals := make([]uint32, 0, bitsets*perBitset+arrays)
	for k := range bitsets {
		base := uint32(k) << 16
		for i := range perBitset {
			vals = append(vals, base+uint32(i*2))
		}
	}
	for k := range arrays {
		vals = append(vals, uint32(bitsets+k)<<16)
	}
	b, err := FromSorted(vals)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func testSparseFixture(t testing.TB, containers int) *Bitmap {
	t.Helper()
	vals := make([]uint32, containers)
	for k := range containers {
		vals[k] = uint32(k) << 16
	}
	b, err := FromSorted(vals)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func drainScratchSet(s *set) {
	// Intentionally do not return oversized test fixtures back to the pool.
	_ = s
}

func TestScratchPoolDropsOversizedSet(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	prev := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prev)

	const rounds = 16
	const reuseAttempts = 32

	t.Run("OversizedMem", func(t *testing.T) {
		denseA := testDenseAndMixedFixture(t, 600, 600)
		denseB := Of(join(1200, 0))
		// Ensure expectBitsets returns 0 so Or uses scratch instead of applyBitsets.
		if expectBitsets(opOr, &denseA.set, &denseB.set) != 0 {
			t.Fatal("fixture bypassed scratch pool via expectBitsets")
		}
		for i := range rounds {
			res := Or(nil, denseA, denseB)
			if i == 0 && res.dataSize() <= maxScratchMemBytes {
				t.Fatalf("fixture dataSize = %d, want > %d", res.dataSize(), maxScratchMemBytes)
			}
			got := scratch.Get().(*set)
			if got.mem.size > maxScratchMemBytes {
				drainScratchSet(got)
				t.Fatalf("round %d: scratch retained mem.size=%d > %d (room=%d)",
					i, got.mem.size, maxScratchMemBytes, got.room)
			}
		}
	})

	t.Run("OversizedIndex", func(t *testing.T) {
		sparseA := testSparseFixture(t, 17000)
		sparseB := Of(join(17000, 0))
		if expectBitsets(opOr, &sparseA.set, &sparseB.set) != 0 {
			t.Fatal("fixture bypassed scratch pool via expectBitsets")
		}
		for i := range rounds {
			res := Or(nil, sparseA, sparseB)
			if i == 0 && res.n <= maxScratchIndexRoom {
				t.Fatalf("fixture containers = %d, want > %d", res.n, maxScratchIndexRoom)
			}
			if i == 0 && res.dataSize() > maxScratchMemBytes {
				t.Fatalf("fixture dataSize = %d, want <= %d", res.dataSize(), maxScratchMemBytes)
			}
			got := scratch.Get().(*set)
			if got.room > maxScratchIndexRoom {
				drainScratchSet(got)
				t.Fatalf("round %d: scratch retained room=%d > %d (mem.size=%d)",
					i, got.room, maxScratchIndexRoom, got.mem.size)
			}
		}
	})

	t.Run("OpenedSliceResetBeforeCapCheck", func(t *testing.T) {
		dense := testDenseAndMixedFixture(t, 600, 0)
		raw, err := dense.AppendBinary(nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) <= maxScratchMemBytes {
			t.Fatalf("encoded size = %d, want > %d", len(raw), maxScratchMemBytes)
		}
		if native {
			opened, err := Open(raw)
			if err != nil {
				t.Fatal(err)
			}
			if !opened.mem.opened || opened.mem.chunk == nil {
				t.Fatalf("Open yielded opened=%v chunk=%v, want opened=true non-nil chunk",
					opened.mem.opened, opened.mem.chunk)
			}
			if opened.mem.size != 0 {
				t.Fatalf("Open yielded unexpected size=%d, want 0", opened.mem.size)
			}
		}

		// Verify release resets opened memory (clearing size to 0) before checking
		// maxScratchMemBytes so a healthy wrapper is not falsely dropped.
		openedMem := memory{
			chunk:  unsafe.Pointer(unsafe.SliceData(raw)),
			size:   uint32(len(raw)),
			opened: true,
		}
		reused := false
		for range reuseAttempts {
			s := &set{room: 64, mem: openedMem}
			release(s)
			got := scratch.Get().(*set)
			if got == s {
				if got.mem.size != 0 || got.mem.opened || got.mem.chunk != nil || got.room != 64 {
					t.Fatalf("returned opened set was not reset: mem=%+v room=%d", got.mem, got.room)
				}
				reused = true
				break
			}
		}
		if !reused {
			t.Fatalf("opened-slice set wrapper was not retained after %d attempts", reuseAttempts)
		}
	})

	t.Run("ReusesNormalSet", func(t *testing.T) {
		smallA := Of(1, 3, 5, 7, 9)
		smallB := Of(2, 4, 6, 8, 10)
		reused := false
		for range reuseAttempts {
			_ = Or(nil, smallA, smallB)
			got := scratch.Get().(*set)
			if got.mem.size > 0 {
				if got.mem.size > maxScratchMemBytes || got.room > maxScratchIndexRoom {
					t.Fatalf("reused set exceeded caps: mem.size=%d room=%d", got.mem.size, got.room)
				}
				reused = true
				break
			}
		}
		if !reused {
			t.Fatalf("normal scratch set was not reused after %d attempts", reuseAttempts)
		}
	})
}

func testBenchBitmap(b *testing.B, seed uint64, bitsets, arrays int) *Bitmap {
	b.Helper()
	r := random(seed)
	var vals []uint32
	for k := range bitsets {
		base := uint32(k) << 16
		for i := range containerSpan {
			if r.IntN(4) == 0 {
				vals = append(vals, base+uint32(i))
			}
		}
	}
	for k := range arrays {
		base := uint32(bitsets+k) << 16
		for i := range 16 {
			vals = append(vals, base+uint32(i*4))
		}
	}
	bm, err := FromSorted(vals)
	if err != nil {
		b.Fatal(err)
	}
	return bm
}

// BenchmarkScratchPoolNormalOps measures And/Or into dst=nil, reused dst, and
// aliasing dst on ~500k-value 25%-density bitmaps that exercise the scratch pool.
func BenchmarkScratchPoolNormalOps(b *testing.B) {
	// 31 bitset containers at 25% density (~508k values) + 6 array containers so
	// expectBitsets returns 0 and dst=nil goes through the scratch pool.
	bmA := testBenchBitmap(b, 1, 31, 6)
	bmB := testBenchBitmap(b, 2, 31, 6)
	if expectBitsets(opOr, &bmA.set, &bmB.set) != 0 {
		b.Fatal("benchmark fixture bypassed scratch pool via expectBitsets")
	}

	b.Run("And/nil", func(b *testing.B) {
		for b.Loop() {
			_ = And(nil, bmA, bmB)
		}
	})
	b.Run("And/reused", func(b *testing.B) {
		var dst Bitmap
		for b.Loop() {
			And(&dst, bmA, bmB)
		}
	})
	b.Run("Or/nil", func(b *testing.B) {
		for b.Loop() {
			_ = Or(nil, bmA, bmB)
		}
	})
	b.Run("Or/reused", func(b *testing.B) {
		var dst Bitmap
		for b.Loop() {
			Or(&dst, bmA, bmB)
		}
	})
	b.Run("Or/alias", func(b *testing.B) {
		alias := bmA.Clone()
		for b.Loop() {
			Or(alias, alias, bmB)
		}
	})
}
