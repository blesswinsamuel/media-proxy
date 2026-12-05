package origin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/blesswinsamuel/media-proxy/internal/config"
)

// S3GetClient abstracts the S3 GetObject operation for testing.
type S3GetClient interface {
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

type S3Loader struct {
	bucket string
	client S3GetClient
}

// NewS3Loader constructs an S3/R2 origin Loader using aws-sdk-go-v2.
func NewS3Loader(ctx context.Context, sc config.SourceConfig) (*S3Loader, error) {
	optFns := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(sc.Region),
	}
	if sc.AccessKeyID != "" && sc.SecretAccessKey != "" {
		optFns = append(optFns, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(sc.AccessKeyID, sc.SecretAccessKey, ""),
		))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, optFns...)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if sc.Endpoint != "" {
			o.BaseEndpoint = aws.String(sc.Endpoint)
		}
		o.UsePathStyle = sc.ForcePathStyle
	})
	return &S3Loader{bucket: sc.Bucket, client: client}, nil
}

// NewS3LoaderWithClient constructs an S3Loader from an explicit client (useful in tests).
func NewS3LoaderWithClient(bucket string, client S3GetClient) *S3Loader {
	return &S3Loader{bucket: bucket, client: client}
}

func (l *S3Loader) Type() string { return "s3" }

func (l *S3Loader) getObject(ctx context.Context, key string, validators OriginMeta) (*s3.GetObjectOutput, error) {
	input := &s3.GetObjectInput{
		Bucket: aws.String(l.bucket),
		Key:    aws.String(strings.TrimPrefix(key, "/")),
	}
	if validators.ETag != "" {
		input.IfNoneMatch = aws.String(validators.ETag)
	} else if validators.LastModified != "" {
		if t, err := http.ParseTime(validators.LastModified); err == nil {
			input.IfModifiedSince = aws.Time(t)
		}
	}
	out, err := l.client.GetObject(ctx, input)
	if err != nil {
		return nil, mapS3Error(err)
	}
	return out, nil
}

func (l *S3Loader) FetchToWriter(ctx context.Context, key string, validators OriginMeta, openWriter func() (io.WriteCloser, error)) (*OriginMeta, error) {
	out, err := l.getObject(ctx, key, validators)
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()

	w, err := openWriter()
	if err != nil {
		return nil, err
	}
	written, err := io.Copy(w, out.Body)
	if err != nil {
		if d, ok := w.(interface{ Discard() }); ok {
			d.Discard()
		} else {
			_ = w.Close()
		}
		return nil, fmt.Errorf("stream s3 object: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("commit s3 object: %w", err)
	}

	return s3OutputToMeta(out, written), nil
}

func (l *S3Loader) OpenStream(ctx context.Context, key string) (io.ReadCloser, *OriginMeta, error) {
	out, err := l.getObject(ctx, key, OriginMeta{})
	if err != nil {
		return nil, nil, err
	}
	cl := int64(-1)
	if out.ContentLength != nil {
		cl = *out.ContentLength
	}
	return out.Body, s3OutputToMeta(out, cl), nil
}

func s3OutputToMeta(out *s3.GetObjectOutput, contentLen int64) *OriginMeta {
	meta := &OriginMeta{
		ETag:          aws.ToString(out.ETag),
		ContentType:   aws.ToString(out.ContentType),
		ContentLength: contentLen,
	}
	if out.LastModified != nil {
		meta.LastModified = out.LastModified.UTC().Format(http.TimeFormat)
	}
	if meta.ContentLength <= 0 && out.ContentLength != nil {
		meta.ContentLength = *out.ContentLength
	}
	return meta
}

func mapS3Error(err error) error {
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) {
		switch respErr.HTTPStatusCode() {
		case http.StatusNotModified:
			return ErrNotModified
		case http.StatusNotFound:
			return fmt.Errorf("%w: %v", ErrNotFound, err)
		case http.StatusForbidden, http.StatusUnauthorized:
			return fmt.Errorf("%w: %v", ErrUpstreamForbidden, err)
		}
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NotModified", "304":
			return ErrNotModified
		case "NoSuchKey", "NotFound":
			return fmt.Errorf("%w: %s", ErrNotFound, apiErr.ErrorCode())
		case "AccessDenied":
			return fmt.Errorf("%w: %s", ErrUpstreamForbidden, apiErr.ErrorCode())
		}
	}
	return err
}

// Keep time import used when ParseTime/TimeFormat are invoked.
var _ = time.RFC1123
