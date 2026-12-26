package channelproto

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSanitizeFileName(t *testing.T) {
	cases := []struct {
		in, fallback, want string
	}{
		{"report.pdf", "attachment", "report.pdf"},
		{"../../etc/passwd", "attachment", "passwd"},
		{`C:\Users\me\data.csv`, "attachment", "data.csv"},
		{"bad\x00name\u202e.txt", "attachment", "badname.txt"},
		{"   ", "file.bin", "file.bin"},
		{"..", "file.bin", "file.bin"},
	}
	for _, tc := range cases {
		if got := SanitizeFileName(tc.in, tc.fallback); got != tc.want {
			t.Fatalf("SanitizeFileName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	longName := strings.Repeat("a", 300) + ".pdf"
	got := SanitizeFileName(longName, "fallback")
	if len(got) > 255 || !strings.HasSuffix(got, ".pdf") {
		t.Fatalf("unexpected truncated name len=%d suffix=%q", len(got), filepath.Ext(got))
	}
}

func TestWriteAndReadDownload(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	stage := filepath.Join(dir, "in.bin")
	if err := os.WriteFile(stage, nil, 0600); err != nil {
		t.Fatal(err)
	}
	payload := []byte("hello inbound channel attachment")
	digest, size, err := WriteDownload(ctx, stage, 1024, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len(payload)) || len(digest) != 64 {
		t.Fatalf("size=%d digest=%q", size, digest)
	}
	got, err := ReadDownload(ctx, stage, digest, size, 1024)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("ReadDownload: %q %v", got, err)
	}

	// Oversized rejected
	stage2 := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(stage2, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := WriteDownload(ctx, stage2, 4, bytes.NewReader(payload)); !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("expected ErrAttachmentTooLarge, got %v", err)
	}

	// Non-empty staging file rejected
	if _, _, err := WriteDownload(ctx, stage, 1024, bytes.NewReader(payload)); !errors.Is(err, ErrDownloadFailed) {
		t.Fatalf("expected ErrDownloadFailed on non-empty staging file, got %v", err)
	}

	// Relative path rejected
	if _, _, err := WriteDownload(ctx, "relative.bin", 1024, bytes.NewReader(payload)); !errors.Is(err, ErrDownloadFailed) {
		t.Fatalf("expected ErrDownloadFailed on relative path, got %v", err)
	}
}

func TestInboundErrorCodesRoundTrip(t *testing.T) {
	for _, cause := range []error{ErrDownloadFailed, ErrDownloadDenied, ErrAttachmentTooLarge} {
		w := wireError(cause)
		if !errors.Is(w.KnownCause(), cause) {
			t.Fatalf("roundtrip failed for %v: got code=%d cause=%v", cause, w.Code, w.KnownCause())
		}
	}
}
