package feishu

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
	"github.com/omengye/deerflow-acp/go-harness/channelproto"
)

const (
	callbackBudget = 2400 * time.Millisecond
	pollHeartbeat  = 5 * time.Second
	maxBatch       = 16 // 16 x 16 KiB stays below the RPC limit even after JSON escaping.
)

type pending struct {
	msg       channelproto.Message
	committed chan struct{}
}

type receiver struct {
	cancel         context.CancelFunc
	ready, stopped chan struct{}
	terminal       error // published by closing stopped
	queue          chan pending
	// Only the serial poll RPC reads/writes the outstanding batch.
	batch         []pending
	cursor, epoch string
	sequence      uint64
}

func (p *Plugin) startReceiver(ctx context.Context) *receiver {
	ctx, cancel := context.WithCancel(ctx)
	r := &receiver{cancel: cancel, ready: make(chan struct{}), stopped: make(chan struct{}), queue: make(chan pending, 64), epoch: rand.Text()}
	appID := p.bound.AppID
	d := dispatcher.NewEventDispatcher("", "")
	d.Config.Logger = silentLogger{}
	d.OnP2MessageReceiveV1(func(ctx context.Context, event *larkim.P2MessageReceiveV1) error {
		msg, ok := normalize(appID, event)
		if !ok {
			return nil
		}
		return r.accept(ctx, msg)
	})
	// The host already supervises the dedicated poll child and backs off on
	// failure. A single reconnect owner also prevents falsely healthy empty polls.
	client := larkws.NewClient(appID, p.bound.Secret, larkws.WithDomain(p.domain),
		larkws.WithEventHandler(d), larkws.WithHttpClient(p.http), larkws.WithLogger(silentLogger{}),
		larkws.WithAutoReconnect(false), larkws.WithOnReady(func() { close(r.ready) }))
	go func() {
		err := client.Start(ctx)
		r.terminal = errUnavailable
		var api *larkws.ClientError
		if errors.As(err, &api) {
			r.terminal = classify(0, api.Code)
			if api.Code == larkws.Forbidden {
				r.terminal = channelproto.ErrPermissionDenied
			}
		}
		close(r.stopped)
	}()
	return r
}

func (r *receiver) accept(ctx context.Context, msg channelproto.Message) error {
	item := pending{msg: msg, committed: make(chan struct{})}
	select {
	case r.queue <- item:
	default:
		return errors.New("Feishu input queue full")
	}
	timer := time.NewTimer(callbackBudget)
	defer timer.Stop()
	select {
	case <-item.committed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("host commit timed out")
	}
}

func (r *receiver) poll(ctx context.Context, committed string) (channelproto.Batch, error) {
	if len(r.batch) != 0 {
		if committed != r.cursor {
			return r.outstanding(), nil
		}
		for _, item := range r.batch {
			close(item.committed)
		}
		r.batch = nil
	}
	timer := time.NewTimer(pollHeartbeat)
	defer timer.Stop()
	select {
	case <-r.stopped:
		return channelproto.Batch{}, r.terminal
	case <-r.ready:
	case <-ctx.Done():
		return channelproto.Batch{}, ctx.Err()
	case <-timer.C:
		return channelproto.Batch{}, errUnavailable
	}
	select {
	case <-r.stopped:
		return channelproto.Batch{}, r.terminal
	case <-ctx.Done():
		return channelproto.Batch{}, ctx.Err()
	case <-timer.C:
		select {
		case <-r.stopped:
			return channelproto.Batch{}, r.terminal
		default:
		}
		return channelproto.Batch{Cursor: committed}, nil
	case first := <-r.queue:
		r.batch = append(r.batch, first)
	}
	r.sequence++
	r.cursor = fmt.Sprintf("%s/%d", r.epoch, r.sequence)
	for len(r.batch) < maxBatch {
		select {
		case next := <-r.queue:
			r.batch = append(r.batch, next)
		default:
			return r.outstanding(), nil
		}
	}
	return r.outstanding(), nil
}

func (r *receiver) outstanding() channelproto.Batch {
	out := channelproto.Batch{Cursor: r.cursor, Messages: make([]channelproto.Message, 0, len(r.batch))}
	for _, item := range r.batch {
		out.Messages = append(out.Messages, item.msg)
	}
	return out
}
