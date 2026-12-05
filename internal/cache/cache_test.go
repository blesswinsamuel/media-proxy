package cache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/blesswinsamuel/media-proxy/internal/config"
)

func TestFsCache_PutOpenSweepAndPrefixDelete(t *testing.T) {
	dir := t.TempDir()
	c, err := NewFsCache(dir, FsCacheOptions{
		TTL:           time.Hour,
		MaxSize:       20,
		SweepInterval: 50 * time.Millisecond,
		TouchInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	if err := c.Put(ctx, "acme/derived/aa112233", []byte("1234567890"), EntryMeta{ContentType: "image/webp", Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	entry, err := c.Open(ctx, "acme/derived/aa112233")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(entry.Body)
	_ = entry.Body.Close()
	if string(got) != "1234567890" || entry.Meta.ContentType != "image/webp" || entry.FilePath == "" {
		t.Fatalf("unexpected open result: %q meta=%+v path=%q", got, entry.Meta, entry.FilePath)
	}

	// Prefix delete removes only matching tenant prefix
	_ = c.Put(ctx, "other/derived/bb112233", []byte("abcdef"), EntryMeta{ContentType: "image/png"})
	removed, err := c.DeletePrefix(ctx, "acme/")
	if err != nil || removed != 1 {
		t.Fatalf("expected 1 removed, got %d err=%v", removed, err)
	}
	if _, err := c.Open(ctx, "acme/derived/aa112233"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after prefix delete, got %v", err)
	}
	if e2, err := c.Open(ctx, "other/derived/bb112233"); err != nil {
		t.Fatalf("expected other tenant entry to survive, got %v", err)
	} else {
		_ = e2.Body.Close()
	}

	// Size-budget eviction
	time.Sleep(25 * time.Millisecond)
	_ = c.Put(ctx, "other/derived/cc112233", []byte("1234567890123456"), EntryMeta{})
	time.Sleep(120 * time.Millisecond)
	if _, err := c.Open(ctx, "other/derived/bb112233"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected oldest entry to be evicted over MaxSize=20, got %v", err)
	}
}

type memS3Object struct {
	data        []byte
	contentType string
	meta        map[string]string
}

type memS3API struct {
	mu   sync.Mutex
	objs map[string]memS3Object
}

func newMemS3API() *memS3API {
	return &memS3API{objs: make(map[string]memS3Object)}
}

func (m *memS3API) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objs[aws.ToString(in.Key)]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
	return &s3.GetObjectOutput{
		Body:        io.NopCloser(bytes.NewReader(obj.data)),
		ContentType: aws.String(obj.contentType),
		Metadata:    obj.meta,
	}, nil
}

func (m *memS3API) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	data, _ := io.ReadAll(in.Body)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[aws.ToString(in.Key)] = memS3Object{
		data:        data,
		contentType: aws.ToString(in.ContentType),
		meta:        in.Metadata,
	}
	return &s3.PutObjectOutput{}, nil
}

func (m *memS3API) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, aws.ToString(in.Key))
	return &s3.DeleteObjectOutput{}, nil
}

func (m *memS3API) DeleteObjects(_ context.Context, in *s3.DeleteObjectsInput, _ ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range in.Delete.Objects {
		delete(m.objs, aws.ToString(o.Key))
	}
	return &s3.DeleteObjectsOutput{}, nil
}

func (m *memS3API) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pref := aws.ToString(in.Prefix)
	var objs []types.Object
	for k := range m.objs {
		if strings.HasPrefix(k, pref) {
			kCopy := k
			objs = append(objs, types.Object{Key: &kCopy})
		}
	}
	return &s3.ListObjectsV2Output{Contents: objs}, nil
}

func (m *memS3API) HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	return &s3.HeadBucketOutput{}, nil
}

func TestTieredCache_L1AndL2BackfillAndPurge(t *testing.T) {
	l1, err := NewFsCache(t.TempDir(), FsCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mock := newMemS3API()
	l2 := NewS3CacheWithClient(config.L2CacheConfig{
		Bucket:            "cache-bkt",
		Prefix:            "cache",
		AsyncWriteWorkers: 2,
		AsyncWriteQueue:   16,
	}, mock, nil)

	tc := NewTieredCache(l1, l2)
	defer tc.Close()

	ctx := context.Background()
	key := "acme/derived/deadbeef00"
	if err := tc.Put(ctx, key, []byte("webp-bytes"), EntryMeta{ContentType: "image/webp", Version: "e1"}); err != nil {
		t.Fatal(err)
	}

	// Wait briefly for async L2 write to land
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mock.mu.Lock()
		_, ok := mock.objs["cache/"+key]
		mock.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// L1 hit
	e, status, _, err := tc.Open(ctx, key)
	if err != nil || status != TierL1Hit {
		t.Fatalf("expected L1_HIT, got status=%s err=%v", status, err)
	}
	_ = e.Body.Close()

	// Evict from L1 only -> next Open hits L2 and backfills L1
	if err := l1.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	e, status, _, err = tc.Open(ctx, key)
	if err != nil || status != TierL2Hit {
		t.Fatalf("expected L2_HIT, got status=%s err=%v", status, err)
	}
	got, _ := io.ReadAll(e.Body)
	_ = e.Body.Close()
	if string(got) != "webp-bytes" || e.Meta.Version != "e1" {
		t.Fatalf("unexpected L2 payload %q meta=%+v", got, e.Meta)
	}

	// Now L1 should be backfilled!
	e, status, _, err = tc.Open(ctx, key)
	if err != nil || status != TierL1Hit {
		t.Fatalf("expected L1_HIT after backfill, got status=%s err=%v", status, err)
	}
	_ = e.Body.Close()

	// Purge across both tiers
	n, err := tc.DeletePrefix(ctx, "acme/")
	if err != nil || n < 2 {
		t.Fatalf("expected purge across L1+L2, got n=%d err=%v", n, err)
	}
	if _, status, _, err := tc.Open(ctx, key); !errors.Is(err, ErrNotFound) || status != TierMiss {
		t.Fatalf("expected MISS after purge, got status=%s err=%v", status, err)
	}
}
