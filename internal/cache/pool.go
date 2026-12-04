package cache

import (
	"io"
	"os"
	"sync"
)

const (
	minBufSize = 64 * 1024
	maxBufSize = 8 * 1024 * 1024
)

var bucketSizes = [...]int{
	64 * 1024,
	256 * 1024,
	1024 * 1024,
	4 * 1024 * 1024,
}

var bufPools = [...]sync.Pool{
	{New: func() any { return make([]byte, 0, bucketSizes[0]) }},
	{New: func() any { return make([]byte, 0, bucketSizes[1]) }},
	{New: func() any { return make([]byte, 0, bucketSizes[2]) }},
	{New: func() any { return make([]byte, 0, bucketSizes[3]) }},
}

// GetBuf returns a pooled byte slice from the smallest bucket (empty, len 0).
func GetBuf() []byte {
	return bufPools[0].Get().([]byte)[:0]
}

// GetBufSized returns an empty byte slice with capacity at least hint,
// sourced from a size-classed pool when hint fits within the pooled buckets.
func GetBufSized(hint int) []byte {
	for i, sz := range bucketSizes {
		if hint <= sz {
			return bufPools[i].Get().([]byte)[:0]
		}
	}
	return make([]byte, 0, hint)
}

// PutBuf returns a byte slice to the appropriate size-classed pool; slices
// smaller than minBufSize or larger than maxBufSize are dropped so the pool
// neither starves callers nor pins huge allocations.
func PutBuf(b []byte) {
	c := cap(b)
	if c < minBufSize || c > maxBufSize {
		return
	}
	b = b[:0]
	for i := len(bucketSizes) - 1; i >= 0; i-- {
		if c >= bucketSizes[i] {
			bufPools[i].Put(b)
			return
		}
	}
}

// ReadAllPooled reads all data from r into a pooled buffer.
// The caller must release the returned slice with PutBuf.
func ReadAllPooled(r io.Reader) ([]byte, error) {
	var buf []byte
	if st, ok := r.(interface{ Stat() (os.FileInfo, error) }); ok {
		if info, err := st.Stat(); err == nil && info.Size() > 0 {
			buf = GetBufSized(int(info.Size()) + 1)
		}
	}
	if buf == nil {
		buf = GetBuf()
	}
	for {
		if len(buf) == cap(buf) {
			nextCap := cap(buf) * 2
			if nextCap <= bucketSizes[len(bucketSizes)-1] {
				next := GetBufSized(nextCap)
				next = append(next, buf...)
				PutBuf(buf)
				buf = next
			} else {
				buf = append(buf, 0)[:len(buf)]
			}
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			PutBuf(buf)
			return nil, err
		}
	}
}
