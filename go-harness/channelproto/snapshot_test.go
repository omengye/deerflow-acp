package channelproto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileSnapshotRequiresSafeNameAndVerifiedBytes(t *testing.T) {
	for _, name := range []string{"", " ", ".", "..", "../file.pdf", `dir\file.pdf`, "drive:file", "line\nfeed", "file\x00", "a\u202exls", strings.Repeat("a", 256)} {
		if ValidFileName(name) {
			t.Errorf("unsafe filename %q", name)
		}
	}
	data := []byte("plain file")
	path := filepath.Join(t.TempDir(), "file.blob")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	file := File{Path: path, Size: int64(len(data)), Name: "报告 01.csv", SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), MimeType: "text/csv; charset=utf-8"}
	got, err := file.ReadSnapshot(t.Context())
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal("verified file rejected", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = file.ReadSnapshot(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatal("missed cancellation", err)
	}
	for _, change := range []func(*File){
		func(f *File) { f.Path = "relative" },
		func(f *File) { f.Path = "https://example.org/file.pdf" },
		func(f *File) { f.Name = ".." },
		func(f *File) { f.Size = 0 },
		func(f *File) { f.Size++ },
		func(f *File) { f.Size = MaxFileBytes + 1 },
		func(f *File) { f.SHA256 = strings.Repeat("a", 64) },
	} {
		bad := file
		change(&bad)
		if _, err = bad.ReadSnapshot(t.Context()); !errors.Is(err, ErrFileNotSent) {
			t.Fatal("invalid file accepted", err)
		}
	}
	if err = os.WriteFile(path, []byte("other file"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = file.ReadSnapshot(t.Context()); !errors.Is(err, ErrFileNotSent) {
		t.Fatal("changed file accepted", err)
	}
}
