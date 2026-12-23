package channelproto

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A name is display metadata. It must never carry a directory, drive, alternate
// data stream, control character or direction override into a provider message.
func ValidFileName(name string) bool {
	return len(name) <= 255 && utf8.ValidString(name) && strings.TrimSpace(name) != "" &&
		name != "." && name != ".." && !strings.ContainsAny(name, "/\\:") &&
		strings.IndexFunc(name, func(r rune) bool {
			return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
		}) == -1
}

func (f File) ReadSnapshot(ctx context.Context) ([]byte, error) {
	if !ValidFileName(f.Name) || f.Size > MaxFileBytes {
		return nil, ErrFileNotSent
	}
	data, err := readSnapshot(ctx, f.Path, f.SHA256, f.Size)
	if err != nil {
		return nil, errors.Join(ErrFileNotSent, err)
	}
	return data, nil
}

func (i Image) ReadSnapshot(ctx context.Context) ([]byte, error) {
	if !ImageMIME(i.MimeType) || i.Size > MaxImageBytes {
		return nil, ErrImageNotSent
	}
	data, err := readSnapshot(ctx, i.Path, i.SHA256, i.Size)
	if err != nil || http.DetectContentType(data) != i.MimeType {
		return nil, errors.Join(ErrImageNotSent, err)
	}
	return data, nil
}

// Recheck the exact bytes that will be uploaded. Do not reopen the path after
// validation since the host and the plugin run in different processes.
func readSnapshot(ctx context.Context, path, digest string, size int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(path) || size <= 0 || len(digest) != 64 {
		return nil, errors.New("invalid outbound snapshot")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return nil, errors.New("snapshot unavailable")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("snapshot open failed")
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) || current.Size() != size {
		return nil, errors.New("snapshot changed")
	}
	data := make([]byte, size)
	if _, err = io.ReadFull(f, data); err != nil {
		return nil, errors.New("snapshot read failed")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var extra [1]byte
	if n, err := f.Read(extra[:]); n != 0 || err != io.EOF || fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		return nil, errors.New("snapshot content changed")
	}
	return data, nil
}
