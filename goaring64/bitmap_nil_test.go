// SPDX-License-Identifier: Apache-2.0

package goaring64

import (
	"slices"
	"testing"
)

func TestNewBuilder64Nil(t *testing.T) {
	d := NewBuilder(nil)
	if d == nil {
		t.Fatal("NewBuilder(nil) returned nil")
	}
	if got := d.Count(); got != 0 {
		t.Fatalf("NewBuilder(nil).Count() = %d, want 0", got)
	}
	if got := d.Bitmap(nil).Count(); got != 0 {
		t.Fatalf("NewBuilder(nil).Bitmap(nil).Count() = %d, want 0", got)
	}

	d.Add(7)
	d.AddSpan(10, 12)
	if got := d.Count(); got != 4 {
		t.Fatalf("Count() after Add/AddSpan = %d, want 4", got)
	}
	b := d.Bitmap(nil)
	if got, want := slices.Collect(b.All()), []uint64{7, 10, 11, 12}; !slices.Equal(got, want) {
		t.Fatalf("Bitmap values = %v, want %v", got, want)
	}

	empty := NewBuilder(new(Bitmap))
	if empty == nil {
		t.Fatal("NewBuilder(new(Bitmap)) returned nil")
	}
	if got := empty.Count(); got != 0 {
		t.Fatalf("NewBuilder(new(Bitmap)).Count() = %d, want 0", got)
	}
}

func TestBitmap64CloneNil(t *testing.T) {
	var b *Bitmap
	c := b.Clone()
	if c == nil {
		t.Fatal("(*Bitmap)(nil).Clone() returned nil")
	}
	if got := c.Count(); got != 0 {
		t.Fatalf("(*Bitmap)(nil).Clone().Count() = %d, want 0", got)
	}
	if got := NewBuilder(c).Count(); got != 0 {
		t.Fatalf("NewBuilder((*Bitmap)(nil).Clone()).Count() = %d, want 0", got)
	}
}
