package feishu

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

// A file upload only creates a resource. It is safe to report a definite
// delivery failure until the distinct reply call begins.
func (p *Plugin) upload(ctx context.Context, in channelproto.Send) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 95*time.Second)
	defer cancel()
	var data []byte
	var err error
	kind, notSent := "file", channelproto.ErrFileNotSent
	if in.Image != nil {
		if in.Image.Size > channelproto.FeishuMaxImageBytes {
			return "", "", channelproto.ErrImageNotSent
		}
		kind, notSent = "image", channelproto.ErrImageNotSent
		data, err = in.Image.ReadSnapshot(ctx)
	} else {
		data, err = in.File.ReadSnapshot(ctx)
	}
	if err != nil {
		return "", "", err
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err = p.ensureToken(ctx); err != nil {
			return "", "", err
		}
		key, err := p.uploadOnce(ctx, data, in.File)
		switch {
		case err == nil && key != "":
			return kind, key, nil
		case errors.Is(err, errTokenInvalid):
			p.token = ""
			continue
		case errors.Is(err, channelproto.ErrPermissionDenied):
			return "", "", channelproto.ErrUploadDenied
		case errors.Is(err, channelproto.ErrRateLimited):
			return "", "", channelproto.ErrRateLimited
		case errors.Is(err, channelproto.ErrInvalidCredentials):
			return "", "", channelproto.ErrInvalidCredentials
		default:
			return "", "", notSent
		}
	}
	return "", "", notSent
}

// The SDK uses Name for the multipart filename. Never expose the blob path.
type namedUpload struct {
	*bytes.Reader
	name string
}

func (u namedUpload) Name() string { return u.name }

func (p *Plugin) uploadOnce(ctx context.Context, data []byte, file *channelproto.File) (string, error) {
	token := larkcore.WithTenantAccessToken(p.token)
	if file != nil {
		// stream preserves original bytes, including MP3, as a downloadable
		// file. Voice and video message types have separate codec requirements.
		body := larkim.NewCreateFileReqBodyBuilder().FileType("stream").FileName(file.Name).
			File(namedUpload{bytes.NewReader(data), file.Name}).Build()
		res, err := p.client.Im.V1.File.Create(ctx, larkim.NewCreateFileReqBuilder().Body(body).Build(), token)
		if err != nil {
			return "", err
		}
		if res.StatusCode == http.StatusOK && res.Success() && res.Data != nil {
			return value(res.Data.FileKey), nil
		}
		return "", classify(res.StatusCode, res.Code)
	}
	body := larkim.NewCreateImageReqBodyBuilder().ImageType("message").Image(bytes.NewReader(data)).Build()
	res, err := p.client.Im.V1.Image.Create(ctx, larkim.NewCreateImageReqBuilder().Body(body).Build(), token)
	if err != nil {
		return "", err
	}
	if res.StatusCode == http.StatusOK && res.Success() && res.Data != nil {
		return value(res.Data.ImageKey), nil
	}
	return "", classify(res.StatusCode, res.Code)
}
