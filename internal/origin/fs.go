package origin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// FSLoader reads local files safely confined inside an os.Root directory.
type FSLoader struct {
	root *os.Root
}

func NewFSLoader(rootDir string) (*FSLoader, error) {
	r, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("open root %q: %w", rootDir, err)
	}
	return &FSLoader{root: r}, nil
}

func (l *FSLoader) Type() string { return "fs" }

func (l *FSLoader) Close() error {
	if l.root != nil {
		return l.root.Close()
	}
	return nil
}

func (l *FSLoader) openFile(itemPath string) (*os.File, *OriginMeta, error) {
	clean := filepath.FromSlash(strings.TrimLeft(itemPath, "/"))
	if clean == "" || clean == "." {
		return nil, nil, ErrNotFound
	}
	f, err := l.root.Open(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, fmt.Errorf("%w: %s", ErrNotFound, itemPath)
		}
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if info.IsDir() {
		f.Close()
		return nil, nil, fmt.Errorf("%w: %s is a directory", ErrNotFound, itemPath)
	}
	etag := fmt.Sprintf(`W/"%x-%x"`, info.Size(), info.ModTime().UnixNano())
	meta := &OriginMeta{
		ETag:          etag,
		LastModified:  info.ModTime().UTC().Format(http.TimeFormat),
		ContentLength: info.Size(),
	}
	return f, meta, nil
}

func (l *FSLoader) FetchToWriter(ctx context.Context, itemPath string, validators OriginMeta, openWriter func() (io.WriteCloser, error)) (*OriginMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, meta, err := l.openFile(itemPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if validators.ETag != "" && validators.ETag == meta.ETag {
		return nil, ErrNotModified
	}

	w, err := openWriter()
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(w, f); err != nil {
		if d, ok := w.(interface{ Discard() }); ok {
			d.Discard()
		} else {
			_ = w.Close()
		}
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return meta, nil
}

func (l *FSLoader) OpenStream(ctx context.Context, itemPath string) (io.ReadCloser, *OriginMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	f, meta, err := l.openFile(itemPath)
	if err != nil {
		return nil, nil, err
	}
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	meta.ContentType = http.DetectContentType(head[:n])
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, meta, nil
}
