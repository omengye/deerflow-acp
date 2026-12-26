package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

func (p *Plugin) download(ctx context.Context, in channelproto.Download) (channelproto.DownloadResult, error) {
	var to replyContext
	if json.Unmarshal([]byte(in.Message.Context), &to) != nil || !identifier(to.Message, "om_") ||
		!identifier(to.Chat, "oc_") || to.Chat != in.Message.Conversation ||
		to.Sender == "" || to.Sender != in.Message.Sender || to.Sender != in.Auth.Owner || in.Message.Group {
		return channelproto.DownloadResult{}, channelproto.ErrDownloadDenied
	}
	if in.MaxBytes <= 0 || in.MaxBytes > channelproto.MaxFileBytes || len(in.Attachment.Source) == 0 || len(in.Attachment.Source) > channelproto.MaxInboundSourceBytes {
		return channelproto.DownloadResult{}, channelproto.ErrDownloadFailed
	}
	var src resourceSource
	if json.Unmarshal(in.Attachment.Source, &src) != nil ||
		src.MessageID != to.Message || !identifier(src.FileKey, "") ||
		(src.Type != "image" && src.Type != "file") {
		return channelproto.DownloadResult{}, channelproto.ErrDownloadFailed
	}
	ctx, cancel := context.WithTimeout(ctx, 95*time.Second)
	defer cancel()
	for attempt := 0; attempt < 2; attempt++ {
		if err := p.ensureToken(ctx); err != nil {
			if errors.Is(err, channelproto.ErrInvalidCredentials) || errors.Is(err, channelproto.ErrRateLimited) {
				return channelproto.DownloadResult{}, err
			}
			if errors.Is(err, channelproto.ErrPermissionDenied) {
				return channelproto.DownloadResult{}, channelproto.ErrDownloadDenied
			}
			return channelproto.DownloadResult{}, channelproto.ErrDownloadFailed
		}
		res, err := p.downloadOnce(ctx, src)
		switch {
		case err == nil && res != nil && res.File != nil:
			var sniff bytes.Buffer
			tee := io.TeeReader(res.File, &limitedBuffer{buf: &sniff, limit: 512})
			digest, size, writeErr := channelproto.WriteDownload(ctx, in.Path, in.MaxBytes, tee)
			if closer, ok := res.File.(io.Closer); ok {
				_ = closer.Close()
			}
			if writeErr != nil {
				return channelproto.DownloadResult{}, writeErr
			}
			name := in.Attachment.Name
			if name == "" && res.FileName != "" {
				name = channelproto.SanitizeFileName(res.FileName, "attachment")
			}
			return channelproto.DownloadResult{
				SHA256:   digest,
				Size:     size,
				MimeType: detectFeishuMIME(in.Attachment.Kind, sniff.Bytes()),
				Name:     name,
			}, nil
		case errors.Is(err, errTokenInvalid):
			p.token = ""
			continue
		case errors.Is(err, channelproto.ErrAttachmentTooLarge):
			return channelproto.DownloadResult{}, channelproto.ErrAttachmentTooLarge
		case errors.Is(err, channelproto.ErrPermissionDenied):
			return channelproto.DownloadResult{}, channelproto.ErrDownloadDenied
		case errors.Is(err, channelproto.ErrRateLimited):
			return channelproto.DownloadResult{}, channelproto.ErrRateLimited
		case errors.Is(err, channelproto.ErrInvalidCredentials):
			return channelproto.DownloadResult{}, channelproto.ErrInvalidCredentials
		default:
			return channelproto.DownloadResult{}, channelproto.ErrDownloadFailed
		}
	}
	return channelproto.DownloadResult{}, channelproto.ErrDownloadFailed
}

func (p *Plugin) downloadOnce(ctx context.Context, src resourceSource) (*larkim.GetMessageResourceResp, error) {
	req := larkim.NewGetMessageResourceReqBuilder().
		MessageId(src.MessageID).
		FileKey(src.FileKey).
		Type(src.Type).
		Build()
	res, err := p.client.Im.V1.MessageResource.Get(ctx, req, larkcore.WithTenantAccessToken(p.token))
	if err != nil {
		var rejected *rejectedHTTP
		if errors.As(err, &rejected) {
			return nil, rejected.reason
		}
		return nil, errUnavailable
	}
	if res.StatusCode == http.StatusOK && res.Success() && res.File != nil {
		return res, nil
	}
	return nil, classify(res.StatusCode, res.Code)
}

type limitedBuffer struct {
	buf   *bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if rem := l.limit - l.buf.Len(); rem > 0 {
		if len(p) > rem {
			l.buf.Write(p[:rem])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func detectFeishuMIME(kind string, head []byte) string {
	if kind == "voice" {
		if len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WAVE" {
			return "audio/wav"
		}
		if (len(head) >= 10 && string(head[:3]) == "ID3") ||
			(len(head) >= 4 && head[0] == 0xff && head[1]&0xe6 == 0xe2 && head[1]&0x18 != 0x08 && head[2]&0x0c != 0x0c && head[2]&0xf0 != 0xf0) {
			return "audio/mpeg"
		}
		if len(head) >= 4 && string(head[:4]) == "OggS" {
			return "audio/ogg"
		}
		if bytes.HasPrefix(head, []byte("#!AMR")) {
			return "audio/amr"
		}
	}
	return http.DetectContentType(head)
}
