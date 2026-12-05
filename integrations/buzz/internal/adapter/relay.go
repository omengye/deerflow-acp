package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/coder/websocket"
	"github.com/nbd-wtf/go-nostr"
)

type relayConn struct{ *websocket.Conn }

func (r *relayConn) read(ctx context.Context) ([]json.RawMessage, error) {
	_, raw, err := r.Read(ctx)
	if err != nil {
		return nil, err
	}
	var frame []json.RawMessage
	if json.Unmarshal(raw, &frame) != nil || len(frame) == 0 {
		return nil, errors.New("invalid relay frame")
	}
	return frame, nil
}
func (r *relayConn) waitOK(ctx context.Context, id string) error {
	for {
		frame, err := r.read(ctx)
		if err != nil {
			return err
		}
		var kind string
		_ = json.Unmarshal(frame[0], &kind)
		if kind == "OK" && len(frame) >= 4 {
			var received string
			var accepted bool
			_ = json.Unmarshal(frame[1], &received)
			_ = json.Unmarshal(frame[2], &accepted)
			if received != id {
				continue
			}
			if !accepted {
				return errors.New("relay rejected event")
			}
			return nil
		}
		if kind == "NOTICE" {
			return errors.New("relay notice")
		}
	}
}
func dialRelay(ctx context.Context, c Config) (*relayConn, error) {
	url := strings.Replace(strings.Replace(c.Buzz.RelayURL, "https://", "wss://", 1), "http://", "ws://", 1)
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(1 << 20)
	r := &relayConn{Conn: conn}
	if err := r.authenticate(ctx, c, url); err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	return r, nil
}

func (r *relayConn) authenticate(ctx context.Context, c Config, url string) error {
	for {
		frame, err := r.read(ctx)
		if err != nil {
			return err
		}
		var kind string
		_ = json.Unmarshal(frame[0], &kind)
		if kind != "AUTH" || len(frame) < 2 {
			continue
		}
		var challenge string
		if json.Unmarshal(frame[1], &challenge) != nil || challenge == "" {
			return errors.New("invalid relay auth challenge")
		}
		event := nostr.Event{CreatedAt: nostr.Now(), Kind: 22242, Tags: nostr.Tags{{"relay", url}, {"challenge", challenge}}}
		if len(c.AuthTag) > 0 {
			event.Tags = append(event.Tags, nostr.Tag(c.AuthTag))
		}
		if err = event.Sign(c.PrivateKey); err != nil {
			return err
		}
		if err = r.writeFrame(ctx, []any{"AUTH", event}); err != nil {
			return err
		}
		return r.waitOK(ctx, event.ID)
	}
}

func (r *relayConn) writeFrame(ctx context.Context, frame []any) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	return r.Write(ctx, websocket.MessageText, raw)
}
