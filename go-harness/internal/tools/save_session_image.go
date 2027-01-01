package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"

	"github.com/HugoSmits86/nativewebp"
	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/hosttool"
	"golang.org/x/image/bmp"
)

// SessionImageLoader is bound to the caller's run. Neither the session nor a
// source path, URL or arbitrary asset ID is chosen by the model.
type SessionImageLoader func(ctx context.Context, messageIndex, imageIndex int) ([]byte, error)

type saveImageInput struct {
	Path         string `json:"path" jsonschema:"required,description=Destination filename including extension within the workspace or a granted additional directory"`
	Format       string `json:"format,omitempty" jsonschema:"description=png / jpeg / jpg / webp / gif / bmp. Defaults to the filename extension and must match it"`
	MessageIndex *int   `json:"message_index,omitempty" jsonschema:"description=User messages containing images only. 1 is the latest (default) and 2 is the preceding one"`
	ImageIndex   *int   `json:"image_index,omitempty" jsonschema:"description=1-based image position in that message in original order (default 1)"`
}

func saveSessionImageTool(paths workspacePaths, load SessionImageLoader) (hosttool.TextTool, error) {
	return inferTool("save_session_image", "Save a picture pasted or attached by the user in this conversation to a new local file. Use once per image. Preserves original bytes for the same format. Conversion produces a still image (first frame for GIF). Creates parent folders and never overwrites existing files.", func(ctx context.Context, in saveImageInput) (string, error) {
		format, err := outputImageFormat(in.Path, in.Format)
		if err != nil {
			return "", harness.MarkToolNotExecuted(err)
		}
		root, path, done, err := paths.open(in.Path, true)
		if err != nil {
			return "", err
		}
		defer done()
		messageIndex, imageIndex := 1, 1
		if in.MessageIndex != nil {
			messageIndex = *in.MessageIndex
		}
		if in.ImageIndex != nil {
			imageIndex = *in.ImageIndex
		}
		data, err := load(ctx, messageIndex, imageIndex)
		if err != nil {
			return "", harness.MarkToolNotExecuted(err)
		}
		data, err = convertSessionImage(ctx, data, format)
		if err != nil {
			return "", harness.MarkToolNotExecuted(err)
		}

		workspaceMutationMu.Lock()
		defer workspaceMutationMu.Unlock()
		if err = ctx.Err(); err != nil {
			return "", harness.MarkToolNotExecuted(err)
		}
		if _, err = root.Lstat(path); err == nil {
			return "", harness.MarkToolNotExecuted(errors.New("destination already exists; choose a new filename"))
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", harness.MarkToolNotExecuted(err)
		}
		if err = publishWorkspaceFile(ctx, root, path, 0600, bytes.NewReader(data), true); err != nil {
			return "", err
		}
		return marshalString(map[string]any{
			"written": true, "path": filepath.Join(root.Name(), path), "format": format, "bytes": len(data),
			"message_index": messageIndex, "image_index": imageIndex,
		})
	})
}

func outputImageFormat(path, requested string) (string, error) {
	normalize := func(value string) string {
		value = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), ".")
		if value == "jpg" {
			return "jpeg"
		}
		return value
	}
	if len(path) > 4096 || strings.ContainsRune(path, 0) || strings.TrimSpace(path) != path {
		return "", errors.New("invalid image destination")
	}
	format := normalize(filepath.Ext(path))
	switch format {
	case "png", "jpeg", "webp", "gif", "bmp":
	default:
		return "", errors.New("path must end in .png, .jpg, .jpeg, .webp, .gif or .bmp")
	}
	if requested != "" && normalize(requested) != format {
		return "", errors.New("format must match the destination file extension")
	}
	return format, nil
}

// Bound decoded memory as well as compressed input. In particular, WebP
// encoding needs multiple full-size working buffers. Serialize conversions
// without holding the workspace mutation lock during codec work.
const maxConversionPixels = 16 << 20

var imageConversionSlot = make(chan struct{}, 1)

func convertSessionImage(ctx context.Context, data []byte, format string) ([]byte, error) {
	cfg, source, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cannot read the session image: %w", err)
	}
	if source == format {
		return data, nil
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 65535 || cfg.Height > 65535 || cfg.Width > maxConversionPixels/cfg.Height {
		return nil, fmt.Errorf("image exceeds conversion limits (%d pixels); save as %s to keep the original", maxConversionPixels, source)
	}
	select {
	case imageConversionSlot <- struct{}{}:
		defer func() { <-imageConversionSlot }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cannot decode %s for conversion: %w", source, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	switch format {
	case "png":
		err = png.Encode(&buf, img)
	case "webp":
		err = nativewebp.Encode(&buf, img, &nativewebp.Options{CompressionLevel: nativewebp.BestSpeed})
	case "gif":
		err = gif.Encode(&buf, img, nil)
	case "jpeg", "bmp":
		// Flatten transparent pixels onto white for opaque destinations.
		dst := image.NewRGBA(img.Bounds())
		draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
		draw.Draw(dst, dst.Bounds(), img, img.Bounds().Min, draw.Over)
		if format == "jpeg" {
			err = jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 95})
		} else {
			err = bmp.Encode(&buf, dst)
		}
	default:
		return nil, errors.New("unsupported output image format")
	}
	if err != nil {
		return nil, fmt.Errorf("cannot encode %s: %w", format, err)
	}
	return buf.Bytes(), nil
}
