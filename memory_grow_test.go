// SPDX-License-Identifier: Apache-2.0

package goaring

import (
	"math"
	"testing"
)

func TestNextChunkSize32BitAndUint32Limits(t *testing.T) {
	const mib = 1 << 20
	type testCase struct {
		name       string
		off        uint32
		curSize    uint32
		size       int
		align      int
		maxArchInt uint64
		want       uint64
		wantOK     bool
	}
	tests := []testCase{
		{
			name:       "InitialMinChunk",
			off:        0,
			curSize:    0,
			size:       16,
			align:      dataAlign,
			maxArchInt: math.MaxInt32,
			want:       minChunk,
			wantOK:     true,
		},
		{
			name:       "NormalDoubling",
			off:        1024,
			curSize:    4096,
			size:       128,
			align:      bitsAlign,
			maxArchInt: math.MaxInt32,
			want:       8192,
			wantOK:     true,
		},
		{
			name:       "NeedExceedsDouble",
			off:        1024,
			curSize:    2048,
			size:       8192,
			align:      bitsAlign,
			maxArchInt: math.MaxInt32,
			want:       1024 + 8192 + bitsAlign,
			wantOK:     true,
		},
		{
			name:       "Int32DoublingNoClamp",
			off:        0,
			curSize:    600 * mib,
			size:       1024,
			align:      bitsAlign,
			maxArchInt: math.MaxInt32,
			want:       1200 * mib,
			wantOK:     true,
		},
		{
			name:       "Int32DoublingClampedToMaxInt32",
			off:        0,
			curSize:    1100 * mib,
			size:       1024,
			align:      bitsAlign,
			maxArchInt: math.MaxInt32,
			want:       math.MaxInt32,
			wantOK:     true,
		},
		{
			name:       "AlignZeroAllowed",
			off:        0,
			curSize:    0,
			size:       16,
			align:      0,
			maxArchInt: math.MaxInt32,
			want:       minChunk,
			wantOK:     true,
		},
		{
			name:       "NegativeSize",
			off:        0,
			curSize:    minChunk,
			size:       -1,
			align:      dataAlign,
			maxArchInt: math.MaxInt32,
			wantOK:     false,
		},
		{
			name:       "NegativeAlign",
			off:        0,
			curSize:    minChunk,
			size:       1,
			align:      -1,
			maxArchInt: math.MaxInt32,
			wantOK:     false,
		},
		{
			name:       "OffExceedsLimit",
			off:        uint32(math.MaxInt32) + 1,
			curSize:    uint32(math.MaxInt32) + 1,
			size:       16,
			align:      dataAlign,
			maxArchInt: math.MaxInt32,
			wantOK:     false,
		},
		{
			name:       "SizeExceedsMaxInt32Limit",
			off:        math.MaxInt32 - 32,
			curSize:    math.MaxInt32 - 32,
			size:       64,
			align:      dataAlign,
			maxArchInt: math.MaxInt32,
			wantOK:     false,
		},
		{
			name:       "SizePlusAlignExceedsRemaining",
			off:        math.MaxUint32 - 16,
			curSize:    math.MaxUint32 - 8,
			size:       64,
			align:      bitsAlign,
			maxArchInt: math.MaxUint32,
			wantOK:     false,
		},
		{
			name:       "AlignExceedsRemainingAfterSize",
			off:        math.MaxUint32 - 64,
			curSize:    math.MaxUint32 - 64,
			size:       64,
			align:      dataAlign,
			maxArchInt: math.MaxUint32,
			wantOK:     false,
		},
	}
	if uint64(math.MaxInt) >= math.MaxUint32 {
		tests = append(tests,
			testCase{
				name:       "Uint32DoublingClampedToMaxUint32",
				off:        0,
				curSize:    2560 * mib,
				size:       1024,
				align:      bitsAlign,
				maxArchInt: math.MaxUint32,
				want:       math.MaxUint32,
				wantOK:     true,
			},
			testCase{
				name:       "ExactLimitMaxUint32",
				off:        math.MaxUint32 - 128,
				curSize:    math.MaxUint32 - 128,
				size:       64,
				align:      64,
				maxArchInt: math.MaxUint32,
				want:       math.MaxUint32,
				wantOK:     true,
			},
		)
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := nextChunkSize(tc.off, tc.curSize, tc.size, tc.align, tc.maxArchInt)
			if ok != tc.wantOK || uint64(got) != tc.want {
				t.Fatalf("nextChunkSize(off=%d, cur=%d, size=%d, align=%d, max=%d) = (%d, %v), want (%d, %v)",
					tc.off, tc.curSize, tc.size, tc.align, tc.maxArchInt, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestMemoryGrabNearMaxUint32PanicsWithoutWrap(t *testing.T) {
	const wantPanic = "goaring: bitmap memory limit exceeded"
	tests := []struct {
		name  string
		mem   memory
		size  int
		align int
		want  uint32
	}{
		{
			name:  "AlignNearMaxUint32",
			mem:   memory{off: math.MaxUint32 - 16, size: math.MaxUint32 - 8},
			size:  64,
			align: bitsAlign,
			want:  math.MaxUint32 - 16,
		},
		{
			name:  "NegativeSize",
			mem:   memory{},
			size:  -1,
			align: dataAlign,
			want:  0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.mem
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				_ = m.grab(tc.size, tc.align)
			}()
			if recovered != wantPanic {
				t.Fatalf("grab(size=%d, align=%d) panic = %#v (m.off=%#x), want %q",
					tc.size, tc.align, recovered, m.off, wantPanic)
			}
			if m.off != tc.want {
				t.Fatalf("grab(size=%d, align=%d) mutated m.off to %#x, want %#x",
					tc.size, tc.align, m.off, tc.want)
			}
		})
	}
}
