package cache

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPoolSizeClasses(t *testing.T) {
	bSmall := GetBuf()
	if cap(bSmall) != bucketSizes[0] {
		t.Errorf("GetBuf cap = %d, want %d", cap(bSmall), bucketSizes[0])
	}
	PutBuf(bSmall)

	bMed := GetBufSized(200 * 1024)
	if cap(bMed) != bucketSizes[1] {
		t.Errorf("GetBufSized(200KiB) cap = %d, want %d", cap(bMed), bucketSizes[1])
	}
	PutBuf(bMed)

	bLarge := GetBufSized(2 * 1024 * 1024)
	if cap(bLarge) != bucketSizes[3] {
		t.Errorf("GetBufSized(2MiB) cap = %d, want %d", cap(bLarge), bucketSizes[3])
	}
	PutBuf(bLarge)

	// Undersized and oversized slices must not panic and should be dropped safely.
	PutBuf(make([]byte, 0, 1024))
	PutBuf(make([]byte, 0, maxBufSize+1))
}

func TestReadAllPooledFileAndReader(t *testing.T) {
	payload := bytes.Repeat([]byte("abcd1234"), 16*1024) // 128 KiB (> minBufSize)
	p := filepath.Join(t.TempDir(), "data.bin")
	if err := os.WriteFile(p, payload, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()

	gotFile, err := ReadAllPooled(f)
	if err != nil {
		t.Fatalf("ReadAllPooled(file): %v", err)
	}
	if !bytes.Equal(gotFile, payload) {
		t.Errorf("file read mismatch: got %d bytes, want %d", len(gotFile), len(payload))
	}
	PutBuf(gotFile)

	gotReader, err := ReadAllPooled(bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("ReadAllPooled(reader): %v", err)
	}
	if !bytes.Equal(gotReader, payload) {
		t.Errorf("reader read mismatch: got %d bytes, want %d", len(gotReader), len(payload))
	}
	PutBuf(gotReader)
}
