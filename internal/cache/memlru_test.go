package cache

import (
	"bytes"
	"testing"
)

func TestMemLRUBehavior(t *testing.T) {
	if m := NewMemLRU(0); m != nil {
		t.Errorf("NewMemLRU(0) = %v, want nil", m)
	}
	var nilLRU *MemLRU
	if _, ok := nilLRU.Get("k"); ok {
		t.Error("nil MemLRU.Get should return false")
	}
	nilLRU.Put("k", []byte("v"))
	nilLRU.Delete("k")

	m := NewMemLRU(100) // max value = 25 bytes
	m.Put("a", []byte("1234567890"))
	m.Put("b", []byte("abcdefghij"))
	// Access "a" so "b" becomes least recently used.
	if got, ok := m.Get("a"); !ok || string(got) != "1234567890" {
		t.Fatalf("Get(a) = %q, %v", got, ok)
	}

	// Oversized entry (> 100/4 = 25 bytes) is skipped.
	m.Put("huge", bytes.Repeat([]byte("x"), 26))
	if _, ok := m.Get("huge"); ok {
		t.Error("oversized entry should be skipped")
	}

	// Copy isolation: mutating caller buffer must not affect cached value.
	src := []byte("mutable-12")
	m.Put("iso", src)
	src[0] = 'X'
	if got, ok := m.Get("iso"); !ok || string(got) != "mutable-12" {
		t.Errorf("copy isolation failed: got %q", got)
	}

	// Fill past 100 bytes; LRU entries should be evicted.
	for _, k := range []string{"c", "d", "e", "f", "g", "h", "i"} {
		m.Put(k, bytes.Repeat([]byte(k), 15))
	}
	if _, ok := m.Get("b"); ok {
		t.Error("expected oldest entry 'b' to be evicted")
	}

	m.Delete("i")
	if _, ok := m.Get("i"); ok {
		t.Error("expected deleted entry 'i' to be absent")
	}
}
