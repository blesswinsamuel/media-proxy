package cache

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/rs/zerolog/log"
)

type TierStatus string

const (
	TierL1Hit TierStatus = "L1_HIT"
	TierL2Hit TierStatus = "L2_HIT"
	TierMiss  TierStatus = "MISS"
)

// TieredCache coordinates an L1 local cache and an optional L2 S3/R2 cache.
type TieredCache struct {
	l1 Cache
	l2 *S3Cache
}

func NewTieredCache(l1 Cache, l2 *S3Cache) *TieredCache {
	if l1 == nil {
		l1 = NewNoopCache()
	}
	return &TieredCache{l1: l1, l2: l2}
}

func (t *TieredCache) L1() Cache   { return t.l1 }
func (t *TieredCache) L2() *S3Cache { return t.l2 }

// Open checks L1 first, then L2 (populating L1 on L2 hit).
func (t *TieredCache) Open(ctx context.Context, key string) (*Entry, TierStatus, time.Duration, error) {
	entry, err := t.l1.Open(ctx, key)
	if err == nil && entry != nil {
		return entry, TierL1Hit, 0, nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		log.Warn().Err(err).Str("key", key).Msg("l1 cache read error")
	}

	if t.l2 == nil {
		return nil, TierMiss, 0, ErrNotFound
	}

	l2Start := time.Now()
	entry, err = t.l2.Open(ctx, key)
	l2Dur := time.Since(l2Start)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			log.Warn().Err(err).Str("key", key).Msg("l2 cache read error")
		}
		return nil, TierMiss, l2Dur, ErrNotFound
	}

	// Populate L1 from the L2 hit so subsequent requests serve from local NVMe.
	data, readErr := io.ReadAll(entry.Body)
	_ = entry.Body.Close()
	if readErr != nil {
		return nil, TierMiss, l2Dur, ErrNotFound
	}
	if err := t.l1.Put(ctx, key, data, entry.Meta); err != nil {
		log.Warn().Err(err).Str("key", key).Msg("failed to backfill l1 from l2")
	}
	entry.Body = newBytesReadSeekCloser(data)
	return entry, TierL2Hit, l2Dur, nil
}

// Put writes synchronously to L1 and schedules an asynchronous L2 upload.
func (t *TieredCache) Put(ctx context.Context, key string, data []byte, meta EntryMeta) error {
	if err := t.l1.Put(ctx, key, data, meta); err != nil {
		return err
	}
	if t.l2 != nil {
		t.l2.PutAsync(key, data, meta)
	}
	return nil
}

func (t *TieredCache) Delete(ctx context.Context, key string) error {
	var firstErr error
	if err := t.l1.Delete(ctx, key); err != nil {
		firstErr = err
	}
	if t.l2 != nil {
		if err := t.l2.Delete(ctx, key); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (t *TieredCache) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	total := 0
	var firstErr error
	n1, err := t.l1.DeletePrefix(ctx, prefix)
	total += n1
	if err != nil {
		firstErr = err
	}
	if t.l2 != nil {
		n2, err := t.l2.DeletePrefix(ctx, prefix)
		total += n2
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return total, firstErr
}

func (t *TieredCache) Close() error {
	var firstErr error
	if err := t.l1.Close(); err != nil {
		firstErr = err
	}
	if t.l2 != nil {
		if err := t.l2.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
