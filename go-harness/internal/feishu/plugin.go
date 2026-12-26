// Package feishu transports owner-bound direct messages from a Feishu custom app.
package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

var errUnavailable = errors.New("Feishu service unavailable")

type credentials struct {
	AppID  string `json:"app_id"`
	Secret string `json:"app_secret"`
}

func (c credentials) valid() bool {
	return identifier(c.AppID, "cli_") && len(c.Secret) > 0 && len(c.Secret) <= 512
}

func storedCredentials(auth channelproto.Auth) (credentials, error) {
	var c credentials
	if json.Unmarshal(auth.Secret, &c) != nil || !c.valid() || c.AppID != auth.Account {
		return credentials{}, channelproto.ErrInvalidCredentials
	}
	return c, nil
}

// Handle is serialized by channelproto.Serve. Only the independent poll process
// owns a receiver. initialize, login and send never establish a WebSocket.
type Plugin struct {
	domain          string
	http            *http.Client
	bound           credentials
	client          *lark.Client
	rx              *receiver
	nextSend        time.Time
	token           string
	tokenUntil      time.Time
	clockOffsetMS   atomic.Int64
	clockCalibrated atomic.Bool
}

type clockTransport struct {
	base   http.RoundTripper
	plugin *Plugin
}

func (t clockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	res, err := base.RoundTrip(req)
	if res != nil {
		if raw := res.Header.Get("Date"); raw != "" {
			if serverTime, parseErr := http.ParseTime(raw); parseErr == nil {
				t.plugin.observeServerTime(serverTime)
			}
		}
	}
	return res, err
}

func (p *Plugin) observeServerTime(serverTime time.Time) {
	p.clockOffsetMS.Store(serverTime.UnixMilli() - time.Now().UnixMilli())
	p.clockCalibrated.Store(true)
}

func (p *Plugin) serverTimeMS() int64 {
	if !p.clockCalibrated.Load() {
		return 0
	}
	return time.Now().UnixMilli() + p.clockOffsetMS.Load()
}

func NewPlugin() *Plugin {
	p := &Plugin{domain: lark.FeishuBaseUrl}
	p.http = &http.Client{
		Timeout:       8 * time.Second,
		Transport:     clockTransport{plugin: p},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return p
}

func (p *Plugin) Close() {
	if p.rx != nil {
		p.rx.cancel()
		<-p.rx.stopped
		p.rx = nil
	}
	p.bound = credentials{}
	p.client = nil
	p.nextSend = time.Time{}
	p.token = ""
	p.tokenUntil = time.Time{}
}

func (p *Plugin) use(c credentials) {
	if p.bound == c && p.client != nil {
		return
	}
	p.Close()
	p.bound = c
	p.client = lark.NewClient(c.AppID, c.Secret, lark.WithOpenBaseUrl(p.domain),
		lark.WithEnableTokenCache(false), lark.WithHttpClient(restTransport{p.http}), lark.WithLogger(silentLogger{}))
}

func (p *Plugin) Handle(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "initialize":
		var in struct {
			Protocol int `json:"protocol"`
		}
		if channelproto.Decode(raw, &in) != nil || in.Protocol != channelproto.Version {
			return nil, errors.New("unsupported protocol")
		}
		return channelproto.FeishuDescriptor(), nil
	case "login.start":
		var in struct {
			Fields credentials `json:"fields"`
		}
		if channelproto.Decode(raw, &in) != nil || !in.Fields.valid() {
			return nil, channelproto.ErrInvalidCredentials
		}
		p.use(in.Fields)
		if err := p.verifyCredentials(ctx); err != nil {
			p.Close()
			return nil, err
		}
		secret, err := json.Marshal(in.Fields)
		if err != nil {
			return nil, err
		}
		return channelproto.Login{State: "confirmed", Auth: &channelproto.Auth{Account: in.Fields.AppID, Secret: secret}, ServerTimeMS: p.serverTimeMS()}, nil
	case "logout", "login.cancel":
		p.Close()
		return map[string]bool{"ok": true}, nil
	case "poll":
		var in channelproto.Poll
		if err := channelproto.Decode(raw, &in); err != nil {
			return nil, err
		}
		c, err := storedCredentials(in.Auth)
		if err != nil {
			return nil, err
		}
		p.use(c)
		if p.rx == nil {
			p.rx = p.startReceiver(ctx)
		}
		batch, err := p.rx.poll(ctx, in.Cursor)
		if err == nil {
			batch.ServerTimeMS = p.serverTimeMS()
		}
		return batch, err
	case "download":
		var in channelproto.Download
		if err := channelproto.Decode(raw, &in); err != nil {
			return nil, err
		}
		c, err := storedCredentials(in.Auth)
		if err != nil {
			return nil, err
		}
		p.use(c)
		return p.download(ctx, in)
	case "send":
		var in channelproto.Send
		if err := channelproto.Decode(raw, &in); err != nil {
			return nil, err
		}
		c, err := storedCredentials(in.Auth)
		if err != nil {
			return nil, err
		}
		p.use(c)
		err = p.reply(ctx, in)
		return map[string]bool{"sent": err == nil}, err
	default:
		return nil, errors.New("unsupported channel method")
	}
}

type silentLogger struct{}

func (silentLogger) Debug(context.Context, ...interface{}) {}
func (silentLogger) Info(context.Context, ...interface{})  {}
func (silentLogger) Warn(context.Context, ...interface{})  {}
func (silentLogger) Error(context.Context, ...interface{}) {}
