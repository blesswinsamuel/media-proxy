package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/blesswinsamuel/media-proxy/internal/config"
	"github.com/rs/zerolog/log"
)

// S3API abstracts S3 operations for L2 cache testing.
type S3API interface {
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	DeleteObject(ctx context.Context, params *s3.DeleteObjectInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
	DeleteObjects(ctx context.Context, params *s3.DeleteObjectsInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error)
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
}

type s3WriteJob struct {
	key  string
	data []byte
	meta EntryMeta
}

// S3Cache is an S3/R2-backed L2 cache with bounded async writes.
type S3Cache struct {
	bucket  string
	prefix  string
	timeout time.Duration
	client  S3API

	onDrop func()

	queue   chan s3WriteJob
	mu      sync.Mutex
	pending map[string]struct{}
	wg      sync.WaitGroup
	closed  bool
}

func NewS3Cache(ctx context.Context, cfg config.L2CacheConfig, onDrop func()) (*S3Cache, error) {
	optFns := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(cfg.Region),
	}
	if cfg.AccessKeyID != "" && cfg.SecretAccessKey != "" {
		optFns = append(optFns, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, optFns...)
	if err != nil {
		return nil, fmt.Errorf("load aws config for l2 cache: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
		o.UsePathStyle = cfg.ForcePathStyle
	})
	return NewS3CacheWithClient(cfg, client, onDrop), nil
}

func NewS3CacheWithClient(cfg config.L2CacheConfig, client S3API, onDrop func()) *S3Cache {
	workers := max(1, cfg.AsyncWriteWorkers)
	qSize := max(16, cfg.AsyncWriteQueue)
	timeout := cfg.Timeout.Duration
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	c := &S3Cache{
		bucket:  cfg.Bucket,
		prefix:  strings.Trim(cfg.Prefix, "/"),
		timeout: timeout,
		client:  client,
		onDrop:  onDrop,
		queue:   make(chan s3WriteJob, qSize),
		pending: make(map[string]struct{}),
	}
	for range workers {
		c.wg.Add(1)
		go c.writeWorker()
	}
	return c
}

func (c *S3Cache) objectKey(key string) string {
	clean := strings.TrimPrefix(key, "/")
	if c.prefix == "" {
		return clean
	}
	return c.prefix + "/" + clean
}

func (c *S3Cache) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	_, err := c.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(c.bucket)})
	return err
}

func (c *S3Cache) Open(ctx context.Context, key string) (*Entry, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	out, err := c.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(c.bucket),
		Key:    aws.String(c.objectKey(key)),
	})
	if err != nil {
		if isS3NotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer out.Body.Close()

	data, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, ErrNotFound
	}

	meta := EntryMeta{
		ContentType:  aws.ToString(out.ContentType),
		ETag:         out.Metadata["etag"],
		LastModified: out.Metadata["last-modified"],
		Version:      out.Metadata["version"],
		Size:         int64(len(data)),
	}
	if meta.ETag == "" {
		meta.ETag = aws.ToString(out.ETag)
	}
	if fu, err := strconv.ParseInt(out.Metadata["fresh-until"], 10, 64); err == nil {
		meta.FreshUntil = fu
	}
	if out.LastModified != nil {
		meta.ModTime = *out.LastModified
	}

	return &Entry{
		Body: newBytesReadSeekCloser(data),
		Meta: meta,
	}, nil
}

func (c *S3Cache) Put(ctx context.Context, key string, data []byte, meta EntryMeta) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	md := map[string]string{}
	if meta.ETag != "" {
		md["etag"] = meta.ETag
	}
	if meta.LastModified != "" {
		md["last-modified"] = meta.LastModified
	}
	if meta.Version != "" {
		md["version"] = meta.Version
	}
	if meta.FreshUntil > 0 {
		md["fresh-until"] = strconv.FormatInt(meta.FreshUntil, 10)
	}
	ct := meta.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}

	_, err := c.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:       aws.String(c.bucket),
		Key:          aws.String(c.objectKey(key)),
		Body:         bytes.NewReader(data),
		ContentType:  aws.String(ct),
		CacheControl: aws.String("public, max-age=31536000, immutable"),
		Metadata:     md,
	})
	return err
}

// PutAsync schedules an asynchronous L2 upload, deduplicating identical in-flight keys.
func (c *S3Cache) PutAsync(key string, data []byte, meta EntryMeta) {
	cp := append([]byte(nil), data...)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if _, exists := c.pending[key]; exists {
		c.mu.Unlock()
		return
	}
	c.pending[key] = struct{}{}
	c.mu.Unlock()

	select {
	case c.queue <- s3WriteJob{key: key, data: cp, meta: meta}:
	default:
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		if c.onDrop != nil {
			c.onDrop()
		}
	}
}

func (c *S3Cache) writeWorker() {
	defer c.wg.Done()
	for job := range c.queue {
		func() {
			defer func() {
				c.mu.Lock()
				delete(c.pending, job.key)
				c.mu.Unlock()
			}()
			if err := c.Put(context.Background(), job.key, job.data, job.meta); err != nil {
				log.Warn().Err(err).Str("key", job.key).Msg("l2 s3 cache write failed")
			}
		}()
	}
}

func (c *S3Cache) NewWriter(ctx context.Context, key string, meta EntryMeta) (CommitWriter, error) {
	return &s3BufferWriter{c: c, ctx: ctx, key: key, meta: meta}, nil
}

func (c *S3Cache) GetMeta(ctx context.Context, key string) (EntryMeta, error) {
	entry, err := c.Open(ctx, key)
	if err != nil {
		return EntryMeta{}, err
	}
	_ = entry.Body.Close()
	return entry.Meta, nil
}

func (c *S3Cache) SetMeta(ctx context.Context, key string, meta EntryMeta) error {
	return ErrNotFound
}

func (c *S3Cache) Delete(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	_, err := c.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(c.bucket),
		Key:    aws.String(c.objectKey(key)),
	})
	return err
}

func (c *S3Cache) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	objPrefix := c.objectKey(prefix)
	var token *string
	deleted := 0
	for {
		listCtx, cancel := context.WithTimeout(ctx, c.timeout)
		out, err := c.client.ListObjectsV2(listCtx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(c.bucket),
			Prefix:            aws.String(objPrefix),
			ContinuationToken: token,
		})
		cancel()
		if err != nil {
			return deleted, err
		}
		if len(out.Contents) > 0 {
			objs := make([]types.ObjectIdentifier, 0, len(out.Contents))
			for _, o := range out.Contents {
				objs = append(objs, types.ObjectIdentifier{Key: o.Key})
			}
			delCtx, delCancel := context.WithTimeout(ctx, c.timeout)
			_, err := c.client.DeleteObjects(delCtx, &s3.DeleteObjectsInput{
				Bucket: aws.String(c.bucket),
				Delete: &types.Delete{Objects: objs, Quiet: aws.Bool(true)},
			})
			delCancel()
			if err != nil {
				return deleted, err
			}
			deleted += len(objs)
		}
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		token = out.NextContinuationToken
	}
	return deleted, nil
}

func (c *S3Cache) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.queue)
	}
	c.mu.Unlock()
	c.wg.Wait()
	return nil
}

func isS3NotFound(err error) bool {
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return true
		}
	}
	return false
}

type bytesReadSeekCloser struct {
	*bytes.Reader
}

func newBytesReadSeekCloser(b []byte) ReadSeekCloserAt {
	return &bytesReadSeekCloser{Reader: bytes.NewReader(b)}
}

func (b *bytesReadSeekCloser) Close() error { return nil }

type s3BufferWriter struct {
	c       *S3Cache
	ctx     context.Context
	key     string
	meta    EntryMeta
	buf     bytes.Buffer
	aborted bool
}

func (w *s3BufferWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *s3BufferWriter) Close() error {
	if w.aborted {
		return nil
	}
	return w.c.Put(w.ctx, w.key, w.buf.Bytes(), w.meta)
}
func (w *s3BufferWriter) Discard() { w.aborted = true; w.buf.Reset() }
