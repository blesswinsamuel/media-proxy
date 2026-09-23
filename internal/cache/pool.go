package cache

import (
	"io"
	"sync"
)

const (
	minBufSize = 64 * 1024
	maxBufSize = 128 * 1024 * 1024
)

var bufPool = sync.Pool{
	New: func() any {
		return make([]byte, 0, minBufSize)
	},
}

// GetBuf returns a pooled byte slice (empty, len 0)
func GetBuf() []byte {
	return bufPool.Get().([]byte)[:0]
}

// PutBuf returns a byte slice to the pool; slices with capacity above
// maxBufSize are dropped so the pool doesn't pin huge allocations
func PutBuf(b []byte) {
	if cap(b) > 0 && cap(b) <= maxBufSize {
		bufPool.Put(b[:0])
	}
}

// ReadAllPooled reads all data from r into a pooled buffer.
// The caller must release the returned slice with PutBuf.
func ReadAllPooled(r io.Reader) ([]byte, error) {
	buf := GetBuf()
	for {
		if len(buf) == cap(buf) {
			buf = append(buf, 0)[:len(buf)]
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
