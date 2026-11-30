package deerflow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/channels"
	"github.com/omengye/deerflow-acp/go-harness/internal/localhost"
	hr "github.com/omengye/deerflow-acp/go-harness/internal/runtime"
	"github.com/omengye/deerflow-acp/go-harness/internal/storage/sqlite"
)

func TestDeleteChannelSessionManagement(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(t.TempDir() + "/channels.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m, err := channels.New(ctx, db.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	store, err := hr.NewStore(ctx, db.DB())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.DB().Exec(`ALTER TABLE harness_channel_messages DROP COLUMN history_deleted;
INSERT INTO harness_channel_messages(instance,account,id,conversation,sender,context,text,status,session_id,client_id,workspace,created_ms)
VALUES('test','bot','m','chat','alice','token','hello','sent','old','c','workspace',1)`); err != nil {
		t.Fatal(err)
	}
	m, err = channels.New(ctx, db.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	c := &Client{channels: m, service: hr.NewService(store, nil, "model")}
	req := localhost.ManagementRequest{Operation: "channel.session.delete", Fields: map[string]json.RawMessage{"id": json.RawMessage(`"test"`), "session_id": json.RawMessage(`"old"`)}}
	if _, err := c.managementChannel(ctx, req); err == nil {
		t.Fatal("missing account accepted")
	}
	req.Fields["account"] = json.RawMessage(`"bot"`)
	value, err := c.managementChannel(ctx, req)
	if data, ok := value.(map[string]bool); err != nil || !ok || !data["release_local"] {
		t.Fatal(value, err)
	}
}

func TestChannelManagementLogoutAndCancelReturnAcknowledgements(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(t.TempDir() + "/channels.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m, err := channels.New(ctx, db.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	if _, err = db.DB().Exec(`INSERT INTO harness_channels(id,manifest,config,revision) VALUES('fixture','{}','{}',1)`); err != nil {
		t.Fatal(err)
	}
	m, err = channels.New(ctx, db.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	c := &Client{channels: m}
	for _, op := range []string{"channel.login.cancel", "channel.logout"} {
		value, err := c.managementChannel(ctx, localhost.ManagementRequest{Operation: op, Fields: map[string]json.RawMessage{"id": json.RawMessage(`"fixture"`)}})
		if err != nil {
			t.Fatal(op, err)
		}
		data, ok := value.(map[string]bool)
		if !ok || len(data) != 1 {
			t.Fatal(op, value)
		}
	}
}

func TestChannelErrorsExposeOnlyHostAuthoredDiagnostics(t *testing.T) {
	var public *localhost.ManagementError
	if err := channelManagementError(&channels.UserError{Message: "choose an existing workspace directory"}); !errors.As(err, &public) {
		t.Fatal("safe actionable diagnostic was hidden")
	}
	if err := channelManagementError(errors.New("provider token=private")); errors.As(err, &public) {
		t.Fatal("provider error escaped redaction")
	}
}
