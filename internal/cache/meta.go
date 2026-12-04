package cache

import (
	"encoding/json"
	"fmt"
)

// OriginalMeta holds validators and freshness info stored alongside a cached
// original, used for TTL-gated upstream revalidation.
type OriginalMeta struct {
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"lastModified,omitempty"`
	// FreshUntil is a unix timestamp; until then the entry is considered
	// fresh and no upstream revalidation is needed.
	FreshUntil int64 `json:"freshUntil,omitempty"`
}

// GetOriginalMeta reads the original-entry metadata for a key. Returns a
// zero-value OriginalMeta if no metadata exists.
func GetOriginalMeta(mc MetaCache, key string) (OriginalMeta, error) {
	data, err := mc.GetMeta(key)
	if err != nil || data == nil {
		return OriginalMeta{}, err
	}
	defer PutBuf(data)
	var meta OriginalMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return OriginalMeta{}, fmt.Errorf("failed to parse original meta: %w", err)
	}
	return meta, nil
}

// SetOriginalMeta writes the original-entry metadata for a key.
func SetOriginalMeta(mc MetaCache, key string, meta OriginalMeta) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return mc.SetMeta(key, data)
}
