package cache

import (
	"container/list"
	"strings"
	"sync"
)

type memLRUEntry struct {
	key   string
	value []byte
}

// MemLRU is a thread-safe, byte-bounded in-memory LRU cache for small
// immutable byte payloads (such as metadata JSON responses).
type MemLRU struct {
	mu        sync.Mutex
	maxBytes  int64
	usedBytes int64
	ll        *list.List
	items     map[string]*list.Element
}

// NewMemLRU creates a MemLRU bounded by maxBytes. Returns nil if maxBytes <= 0.
func NewMemLRU(maxBytes int64) *MemLRU {
	if maxBytes <= 0 {
		return nil
	}
	return &MemLRU{
		maxBytes: maxBytes,
		ll:       list.New(),
		items:    make(map[string]*list.Element),
	}
}

// Get returns the cached byte slice for key, promoting it to the front.
// Callers must treat the returned slice as read-only.
func (m *MemLRU) Get(key string) ([]byte, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if elem, ok := m.items[key]; ok {
		m.ll.MoveToFront(elem)
		return elem.Value.(*memLRUEntry).value, true
	}
	return nil, false
}

// Put stores a copy of value under key, evicting oldest entries if needed to
// stay within maxBytes. Single values larger than maxBytes/4 are skipped.
func (m *MemLRU) Put(key string, value []byte) {
	if m == nil {
		return
	}
	n := int64(len(value))
	if n > m.maxBytes/4 {
		return
	}
	cp := make([]byte, len(value))
	copy(cp, value)

	m.mu.Lock()
	defer m.mu.Unlock()

	if elem, ok := m.items[key]; ok {
		entry := elem.Value.(*memLRUEntry)
		m.usedBytes += n - int64(len(entry.value))
		entry.value = cp
		m.ll.MoveToFront(elem)
	} else {
		elem := m.ll.PushFront(&memLRUEntry{key: key, value: cp})
		m.items[key] = elem
		m.usedBytes += n
	}

	for m.usedBytes > m.maxBytes {
		tail := m.ll.Back()
		if tail == nil {
			break
		}
		m.removeElement(tail)
	}
}

// Delete removes key from the cache if present.
func (m *MemLRU) Delete(key string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if elem, ok := m.items[key]; ok {
		m.removeElement(elem)
	}
}

// DeletePrefix removes all keys starting with prefix and returns how many were removed.
func (m *MemLRU) DeletePrefix(prefix string) int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	removed := 0
	for k, elem := range m.items {
		if strings.HasPrefix(k, prefix) {
			m.removeElement(elem)
			removed++
		}
	}
	return removed
}

func (m *MemLRU) removeElement(elem *list.Element) {
	m.ll.Remove(elem)
	entry := elem.Value.(*memLRUEntry)
	delete(m.items, entry.key)
	m.usedBytes -= int64(len(entry.value))
}
