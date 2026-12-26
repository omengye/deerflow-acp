package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

var errTokenInvalid = errors.New("Feishu tenant token rejected")

// The SDK's typed IM resource decodes the body before returning a response.
// Preserve explicit gateway rejections even if their bodies are empty or HTML.
type restTransport struct{ client *http.Client }

type rejectedHTTP struct {
	reason error
	header http.Header
}

func (e *rejectedHTTP) Error() string { return e.reason.Error() }
func (e *rejectedHTTP) Unwrap() error { return e.reason }

func (t restTransport) Do(req *http.Request) (*http.Response, error) {
	client := t.client
	isResourceDownload := req.Method == http.MethodGet && req.URL != nil && strings.Contains(req.URL.Path, "/resources/")
	if strings.HasPrefix(req.Header.Get("Content-Type"), "multipart/form-data") || isResourceDownload {
		// Keep short timeouts for token and message calls. Large uploads and
		// resource downloads have their own budget and reuse the same transport.
		client = &http.Client{Transport: client.Transport, CheckRedirect: client.CheckRedirect, Timeout: 90 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if isResourceDownload && res.StatusCode == http.StatusOK && res.ContentLength > channelproto.MaxFileBytes {
		res.Body.Close()
		return nil, &rejectedHTTP{channelproto.ErrAttachmentTooLarge, res.Header}
	}
	var reason error
	switch res.StatusCode {
	case http.StatusUnauthorized:
		reason = errTokenInvalid
	case http.StatusForbidden:
		reason = channelproto.ErrPermissionDenied
	case http.StatusNotFound, http.StatusGone:
		reason = channelproto.ErrReplyUnavailable
	case http.StatusTooManyRequests:
		reason = channelproto.ErrRateLimited
	default:
		return res, nil
	}
	res.Body.Close()
	return nil, &rejectedHTTP{reason, res.Header}
}

func classify(status, code int) error {
	switch code {
	case 10005, 10015, 50003, 99991543:
		return channelproto.ErrInvalidCredentials
	case 99991661, 99991663, 99991665, 99991671:
		return errTokenInvalid
	case 10014, 99991401, 99991662, 99991672, 99991673, 99991676, 230002, 230006, 230013, 230017, 230018, 230027, 230035, 230038:
		return channelproto.ErrPermissionDenied
	case 230011, 230019, 230050, 232009:
		return channelproto.ErrReplyUnavailable
	case 99991400, 230020:
		return channelproto.ErrRateLimited
	case 230001, 230015, 230022, 230025, 230028, 230054, 230055, 230075:
		return channelproto.ErrSendRejected
	}
	switch status {
	case http.StatusForbidden:
		return channelproto.ErrPermissionDenied
	case http.StatusTooManyRequests:
		return channelproto.ErrRateLimited
	}
	return errUnavailable
}

func (p *Plugin) verifyCredentials(ctx context.Context) error {
	p.token = ""
	res, err := p.client.GetTenantAccessTokenBySelfBuiltApp(ctx, &larkcore.SelfBuiltTenantAccessTokenReq{
		AppID: p.bound.AppID, AppSecret: p.bound.Secret,
	})
	if err != nil {
		var rejected *rejectedHTTP
		if errors.As(err, &rejected) {
			if errors.Is(rejected, errTokenInvalid) {
				return channelproto.ErrInvalidCredentials
			}
			if errors.Is(rejected, channelproto.ErrReplyUnavailable) {
				return errUnavailable
			}
			return rejected.reason
		}
		return errUnavailable
	}
	if res.StatusCode != http.StatusOK || !res.Success() || res.TenantAccessToken == "" || res.Expire <= 0 {
		if res.StatusCode == http.StatusUnauthorized || res.Code == 10003 {
			return channelproto.ErrInvalidCredentials
		}
		return classify(res.StatusCode, res.Code)
	}
	p.token = res.TenantAccessToken
	ttl := time.Duration(min(res.Expire, 7200)) * time.Second
	p.tokenUntil = time.Now().Add(ttl - min(time.Minute, ttl/2))
	return nil
}

func waitUntil(ctx context.Context, when time.Time) error {
	delay := time.Until(when)
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p *Plugin) ensureToken(ctx context.Context) error {
	if p.token != "" && time.Now().Before(p.tokenUntil) {
		return nil
	}
	// A failed token request cannot have published a message.
	err := p.verifyCredentials(ctx)
	if errors.Is(err, errUnavailable) || errors.Is(err, errTokenInvalid) {
		return channelproto.ErrSendRejected
	}
	return err
}

func (p *Plugin) reply(ctx context.Context, in channelproto.Send) error {
	var to replyContext
	if json.Unmarshal([]byte(in.Message.Context), &to) != nil || !identifier(to.Message, "om_") ||
		!identifier(to.Chat, "oc_") || to.Chat != in.Message.Conversation ||
		to.Sender == "" || to.Sender != in.Message.Sender || to.Sender != in.Auth.Owner {
		return channelproto.ErrReplyUnavailable
	}
	if in.Key == "" || in.Message.Group {
		return channelproto.ErrSendRejected
	}
	kind, field, value := "text", "text", in.Text
	if in.File != nil || in.Image != nil {
		if in.Text != "" || (in.File != nil && in.Image != nil) {
			return channelproto.ErrSendRejected
		}
		// Validate the original reply destination before any bytes leave the
		// machine. Reuse the returned key if the reply itself is rejected.
		var err error
		kind, value, err = p.upload(ctx, in)
		if err != nil {
			return err
		}
		field = kind + "_key"
	} else if strings.TrimSpace(in.Text) == "" {
		return channelproto.ErrSendRejected
	}
	// The 48-character uuid is stable throughout the host outbox item's lifetime.
	sum := sha256.Sum256([]byte(p.bound.AppID + "\x00" + in.Key))
	id := hex.EncodeToString(sum[:24])
	content, err := json.Marshal(map[string]string{field: value})
	if err != nil {
		return err
	}
	body := larkim.NewReplyMessageReqBodyBuilder().MsgType(kind).Content(string(content)).Uuid(id).Build()
	req := larkim.NewReplyMessageReqBuilder().MessageId(to.Message).Body(body).Build()
	for attempt := 0; attempt < 2; attempt++ {
		if err := waitUntil(ctx, p.nextSend); err != nil {
			return channelproto.ErrSendRejected
		}
		if err := p.ensureToken(ctx); err != nil {
			return err
		}
		p.nextSend = time.Now().Add(200 * time.Millisecond)
		header, err := p.sendOnce(ctx, req)
		if errors.Is(err, errTokenInvalid) {
			p.token = ""
			if attempt == 0 {
				continue
			}
			return channelproto.ErrSendRejected
		}
		if !errors.Is(err, channelproto.ErrRateLimited) || attempt == 1 {
			return err
		}
		retry := time.Second
		reset := header.Get("x-ogw-ratelimit-reset")
		if reset == "" {
			reset = header.Get("Retry-After")
		}
		if reset != "" {
			sec, parseErr := strconv.Atoi(reset)
			if parseErr != nil || sec > 2 || sec < 0 {
				return err
			}
			retry = max(200*time.Millisecond, time.Duration(sec)*time.Second)
		}
		p.nextSend = time.Now().Add(retry)
	}
	return channelproto.ErrRateLimited
}

func (p *Plugin) sendOnce(ctx context.Context, req *larkim.ReplyMessageReq) (http.Header, error) {
	res, err := p.client.Im.V1.Message.Reply(ctx, req, larkcore.WithTenantAccessToken(p.token))
	if err != nil {
		var rejected *rejectedHTTP
		if errors.As(err, &rejected) {
			return rejected.header, rejected.reason
		}
		return nil, errUnavailable
	}
	if res.StatusCode == http.StatusOK && res.Success() && res.Data != nil && value(res.Data.MessageId) != "" {
		return nil, nil
	}
	return res.Header, classify(res.StatusCode, res.Code)
}
