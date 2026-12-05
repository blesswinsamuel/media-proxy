package cache

import (
	"context"
	"io"
)

// NoopCache implements Cache as a no-op (used when caching is disabled).
type NoopCache struct{}

func NewNoopCache() *NoopCache { return &NoopCache{} }

func (n *NoopCache) Open(context.Context, string) (*Entry, error) {
	return nil, ErrNotFound
}

func (n *NoopCache) Put(context.Context, string, []byte, EntryMeta) error {
	return nil
}

func (n *NoopCache) NewWriter(context.Context, string, EntryMeta) (CommitWriter, error) {
	return noopWriter{}, nil
}

func (n *NoopCache) GetMeta(context.Context, string) (EntryMeta, error) {
	return EntryMeta{}, ErrNotFound
}

func (n *NoopCache) SetMeta(context.Context, string, EntryMeta) error { return nil }
func (n *NoopCache) Delete(context.Context, string) error             { return nil }
func (n *NoopCache) DeletePrefix(context.Context, string) (int, error) {
	return 0, nil
}
func (n *NoopCache) Close() error { return nil }

type noopWriter struct{}

func (noopWriter) Write(p []byte) (int, error) { return len(p), nil }
func (noopWriter) Close() error                { return nil }
func (noopWriter) Discard()                    {}

var _ io.Writer = noopWriter{}
