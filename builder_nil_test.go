// SPDX-License-Identifier: Apache-2.0

package goaring

import (
	"slices"
	"testing"
)

func TestNewBuilderNil(t *testing.T) {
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
	d.AddRange(10, 13)
	if got := d.Count(); got != 4 {
		t.Fatalf("Count() after Add/AddRange = %d, want 4", got)
	}
	b := d.Bitmap(nil)
	if got, want := slices.Collect(b.All()), []uint32{7, 10, 11, 12}; !slices.Equal(got, want) {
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

func TestBitmapCloneNil(t *testing.T) {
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
