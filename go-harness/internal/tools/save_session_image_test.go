package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/session"
	"github.com/omengye/deerflow-acp/go-harness/internal/testutil"
)

func clipboardPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 32, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.NRGBA{R: 255, A: 255})
		}
	}
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestConvertSessionImage(t *testing.T) {
	src := clipboardPNG(t)
	for _, format := range []string{"png", "jpeg", "webp", "bmp", "gif"} {
		t.Run(format, func(t *testing.T) {
			out, err := convertSessionImage(t.Context(), src, format)
			if err != nil {
				t.Fatal(err)
			}
			img, actual, err := image.Decode(bytes.NewReader(out))
			if err != nil || actual != format || img.Bounds() != image.Rect(0, 0, 32, 16) {
				t.Fatalf("format %s, err %v", actual, err)
			}
			r, g, b, _ := img.At(5, 5).RGBA()
			if r < 60000 || g > 3000 || b > 3000 {
				t.Fatal("opaque red pixel changed", r, g, b)
			}
			r, g, b, a := img.At(25, 5).RGBA()
			switch format {
			case "png", "webp":
				if a != 0 {
					t.Fatal("lost alpha")
				}
			case "jpeg", "bmp":
				if min(r, g, b) < 62000 || a != 65535 {
					t.Fatal("transparent pixels were not composited over white")
				}
			}
			same, err := convertSessionImage(t.Context(), out, format)
			if err != nil || !bytes.Equal(same, out) {
				t.Fatalf("same-format save changed bytes: %v", err)
			}
			roundtrip, err := convertSessionImage(t.Context(), out, "png")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := png.Decode(bytes.NewReader(roundtrip)); err != nil {
				t.Fatal(err)
			}
		})
	}
	if _, err := convertSessionImage(t.Context(), src[:10], "png"); err == nil {
		t.Fatal("invalid header accepted")
	}
}

func TestSaveSessionImageWorkspace(t *testing.T) {
	base := testutil.CanonicalTempDir(t)
	cwd, extra := filepath.Join(base, "main"), filepath.Join(base, "extra")
	for _, dir := range []string{cwd, extra} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	dirs, err := session.AdditionalDirectories(cwd, []string{extra})
	if err != nil {
		t.Fatal(err)
	}
	var roots session.WorkspaceRoots
	roots.Replace("session", dirs)
	ctx := roots.Context(t.Context())
	src := clipboardPNG(t)
	var calls int
	load := func(_ context.Context, message, index int) ([]byte, error) {
		calls++
		if message != 1 || index != 1 {
			t.Fatalf("unexpected selection %d/%d", message, index)
		}
		return src, nil
	}
	find := func(mode, approval string) tool.InvokableTool {
		req := harness.RunRequest{Session: harness.Session{ID: "session", CWD: cwd, Mode: mode, ApprovalMode: approval}}
		items, cleanup, err := ConfiguredWorkspaceFactory(ctx, req, nil, load)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cleanup() })
		for _, item := range items {
			info, err := item.Info(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if info.Name == "save_session_image" {
				return item.(tool.InvokableTool)
			}
		}
		return nil
	}
	if find("plan", "") != nil || find("", harness.ApprovalReadOnly) != nil {
		t.Fatal("read-only session has an image writer")
	}
	save := find("", "")
	if save == nil {
		t.Fatal("no image writer")
	}
	run := func(path, format string) (string, error) {
		args, _ := json.Marshal(saveImageInput{Path: path, Format: format})
		return save.InvokableRun(ctx, string(args))
	}
	for _, pair := range [][2]string{
		{"../escape.png", ""}, {filepath.Join(base, "outside.png"), ""},
		{"bad.txt", "png"}, {"bad.png", "jpeg"}, {"bad", ""}, {"", "png"},
	} {
		if _, err := run(pair[0], pair[1]); err == nil {
			t.Fatalf("accepted %q", pair)
		}
	}
	if _, err := save.InvokableRun(ctx, `{"path":"test.png","session_id":"other"}`); err == nil || calls != 0 {
		t.Fatal("unexpected access to image content")
	}
	name := filepath.Join("子目录", "截图.PNG")
	result, err := run(name, "PNG")
	if err != nil {
		t.Fatal(err)
	}
	var resultBody struct {
		Path, Format string
		Bytes        int
	}
	if json.Unmarshal([]byte(result), &resultBody) != nil || resultBody.Path != filepath.Join(cwd, name) || resultBody.Format != "png" || resultBody.Bytes != len(src) {
		t.Fatal(result)
	}
	original, err := os.ReadFile(filepath.Join(cwd, name))
	if err != nil || !bytes.Equal(src, original) {
		t.Fatal("incorrect copy", err)
	}
	if err = os.WriteFile(filepath.Join(cwd, name), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	var rejected *harness.ToolNotExecutedError
	if _, err = run(name, ""); !errors.As(err, &rejected) {
		t.Fatal("overwrite allowed", err)
	}
	if b, err := os.ReadFile(filepath.Join(cwd, name)); err != nil || string(b) != "keep" {
		t.Fatal("existing contents changed")
	}
	target := filepath.Join(extra, "new", "test.JPG")
	if _, err = run(target, "jpeg"); err != nil {
		t.Fatal(err)
	}
	if out, err := os.ReadFile(target); err != nil {
		t.Fatal(err)
	} else if _, actual, err := image.Decode(bytes.NewReader(out)); err != nil || actual != "jpeg" {
		t.Fatal(actual, err)
	}
}
