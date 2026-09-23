package cache

import "io"

type NoopCache struct {
}

func NewNoopCache() Cache {
	return &NoopCache{}
}

// Get gets the file from local filesystem
func (c *NoopCache) Get(key string) ([]byte, error) {
	return nil, nil
}

// Put puts a file into the filesystem cache
func (c *NoopCache) Put(key string, data []byte) error {
	return nil
}

// Exists checks if a file exists in the filesystem cache
func (c *NoopCache) Exists(key string) (bool, error) {
	return false, nil
}

// GetStream always returns nil (cache miss)
func (c *NoopCache) GetStream(key string) (io.ReadSeekCloser, error) {
	return nil, nil
}
