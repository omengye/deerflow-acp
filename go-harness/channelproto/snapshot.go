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

// SanitizeFileName turns an untrusted provider display name into a bounded,
// single-segment filename safe for session attachments.
func SanitizeFileName(name, fallback string) string {
	name = strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	var b strings.Builder
	for _, r := range name {
		if r == ':' || unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = fallback
	}
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = "attachment"
	}
	if len(cleaned) > 255 {
		ext := filepath.Ext(cleaned)
		if len(ext) > 32 {
			ext = ""
		}
		limit := 255 - len(ext)
		stem := cleaned[:min(len(cleaned), limit)]
		for len(stem) > 0 && !utf8.ValidString(stem) {
			stem = stem[:len(stem)-1]
		}
		if stem == "" {
			return "attachment" + ext
		}
		cleaned = stem + ext
	}
	return cleaned
}

// WriteDownload streams bounded bytes into an empty regular staging file
// pre-created by the host, verifying it is not a symlink and enforcing maxBytes.
func WriteDownload(ctx context.Context, path string, maxBytes int64, r io.Reader) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if !filepath.IsAbs(path) || maxBytes <= 0 || maxBytes > MaxFileBytes {
		return "", 0, ErrDownloadFailed
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		return "", 0, ErrDownloadFailed
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return "", 0, ErrDownloadFailed
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) || current.Size() != 0 {
		return "", 0, ErrDownloadFailed
	}
	h := sha256.New()
	limited := io.LimitReader(r, maxBytes+1)
	n, err := io.Copy(io.MultiWriter(f, h), limited)
	if err != nil {
		if ctx.Err() != nil {
			return "", 0, ctx.Err()
		}
		return "", 0, ErrDownloadFailed
	}
	if n > maxBytes {
		return "", 0, ErrAttachmentTooLarge
	}
	if n == 0 {
		return "", 0, ErrDownloadFailed
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), n, nil
}

// ReadDownload verifies and reads back bytes written to a host staging file.
func ReadDownload(ctx context.Context, path, digest string, size, maxBytes int64) ([]byte, error) {
	if size <= 0 || maxBytes <= 0 || size > maxBytes || size > MaxFileBytes {
		return nil, ErrAttachmentTooLarge
	}
	return readSnapshot(ctx, path, digest, size)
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
