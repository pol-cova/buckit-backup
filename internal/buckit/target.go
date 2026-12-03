package buckit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

func openTarget(ctx context.Context, s Settings) (Target, error) {
	if s.To == "" {
		return nil, errors.New("choose storage with --to (for example file:///var/backups/buckit)")
	}
	u, err := url.Parse(s.To)
	if err != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid storage URL (no query string or fragment)")
	}
	if u.User != nil && u.Scheme != "sftp" {
		return nil, errors.New("put storage credentials in secrets, not in the URL")
	}
	prefix := strings.Trim(u.Path, "/")
	if strings.Contains(u.Path, "\\") {
		return nil, errors.New("storage URL paths must use forward slashes")
	}
	switch u.Scheme {
	case "file":
		if u.Path == "" || (u.Host != "" && u.Host != "localhost") {
			return nil, errors.New("use file:///absolute/path for local storage")
		}
		dir, err := sqlitePath(s.To)
		if err != nil {
			return nil, err
		}
		return &localTarget{dir}, nil
	case "gs":
		if u.Host == "" || u.Port() != "" {
			return nil, errors.New("use gs://bucket/optional-prefix")
		}
		return newGCS(ctx, u.Host, prefix, s)
	case "s3", "r2", "b2", "wasabi", "spaces", "minio":
		if u.Host == "" || u.Port() != "" {
			return nil, errors.New("use s3://bucket/optional-prefix or r2://bucket/optional-prefix")
		}
		return newS3(u.Scheme, u.Host, prefix, s)
	case "gdrive":
		if prefix != "" || u.Port() != "" {
			return nil, errors.New("use gdrive:// or gdrive://folderID")
		}
		return newDrive(ctx, u.Host, s)
	case "sftp":
		return newSFTP(ctx, u, s)
	default:
		return nil, errors.New("storage URL must start with file://, gs://, s3://, r2://, gdrive:// or sftp://")
	}
}

func objectKey(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "/" + key
}

func secureEndpoint(value string) (*url.URL, error) {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return nil, errors.New("invalid storage endpoint URL")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil, errors.New("storage endpoints require HTTPS except on loopback")
	}
	return u, nil
}

func isLoopback(host string) bool {
	return host == "localhost" || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
}

type localTarget struct{ root string }

func (l *localTarget) path(key string) string { return filepath.Join(l.root, filepath.FromSlash(key)) }
func (l *localTarget) Put(ctx context.Context, key string, r io.Reader) error {
	return putLocal(ctx, l.path(key), r)
}

func putLocal(ctx context.Context, path string, r io.Reader) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".buckit-partial-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, copyErr := io.Copy(tmp, r)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if err := errors.Join(copyErr, syncErr, closeErr, ctx.Err()); err != nil {
		return err
	}
	return os.Link(tmp.Name(), path)
}

func (l *localTarget) Open(_ context.Context, key string) (io.ReadCloser, error) {
	return os.Open(l.path(key))
}
func (l *localTarget) Delete(_ context.Context, key string) error {
	err := os.Remove(l.path(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
func (l *localTarget) List(_ context.Context, prefix string) ([]string, error) {
	items, err := os.ReadDir(l.path(prefix))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, item := range items {
		if item.Type().IsRegular() {
			keys = append(keys, fmt.Sprintf("%s%s", prefix, item.Name()))
		}
	}
	return keys, nil
}
func (*localTarget) Close() error { return nil }
