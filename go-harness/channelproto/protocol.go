// Package channelproto defines the bounded stdio protocol for trusted channel plugins.
// Plugins transport messages; only the host admits and executes agent work.
package channelproto

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
)

const Version = 1
const MaxFrame = 4 << 20

type Field struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Secret   bool   `json:"secret,omitempty"`
	Required bool   `json:"required,omitempty"`
	Login    bool   `json:"login,omitempty"`
}
type Descriptor struct {
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	Version              string   `json:"version"`
	Protocol             int      `json:"protocol"`
	Login                []string `json:"login"`
	Messages             []string `json:"messages"`
	Fields               []Field  `json:"fields"`
	RequiresReplyContext bool     `json:"requires_reply_context,omitempty"`
	// IndependentPoll permits polling in a second process using explicit auth
	// and the host's committed cursor, without process-local login state.
	IndependentPoll bool `json:"independent_poll,omitempty"`
	// IndependentFeedback advertises stateless progress/typing methods that the
	// host may call in a separate, disposable process. Optional feedback must
	// never share the final answer's transport or delivery state.
	IndependentFeedback bool `json:"independent_feedback,omitempty"`
	// Independent opt-ins for Send.Image and Send.File. Messages describes inbound types.
	OutboundImages bool `json:"outbound_images,omitempty"`
	OutboundFiles  bool `json:"outbound_files,omitempty"`
	// Independent opt-ins for inbound Message.Attachments and the download RPC.
	InboundImages bool `json:"inbound_images,omitempty"`
	InboundFiles  bool `json:"inbound_files,omitempty"`
	InboundVoice  bool `json:"inbound_voice,omitempty"`
}
type Auth struct {
	Account string          `json:"account"`
	Owner   string          `json:"owner"`
	Secret  json.RawMessage `json:"secret"`
}
type Login struct {
	ID           string `json:"id"`
	State        string `json:"state"`
	QR           string `json:"qr,omitempty"`
	ExpiresIn    int    `json:"expires_in,omitempty"`
	Auth         *Auth  `json:"auth,omitempty"`
	ServerTimeMS int64  `json:"server_time_ms,omitempty"`
}
type InboundAttachment struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"` // "image", "file", "voice"
	Name       string          `json:"name,omitempty"`
	MimeType   string          `json:"mime_type,omitempty"`
	Size       int64           `json:"size,omitempty"`
	DurationMS int64           `json:"duration_ms,omitempty"`
	Transcript string          `json:"transcript,omitempty"`
	Source     json.RawMessage `json:"source,omitempty"`
}

type Message struct {
	ID string `json:"id"`
	// CreatedMS is the provider's creation time, preserved across redelivery.
	CreatedMS    int64               `json:"created_ms,omitempty"`
	Conversation string              `json:"conversation"`
	Sender       string              `json:"sender"`
	Context      string              `json:"context"`
	Text         string              `json:"text"`
	QuotedText   string              `json:"quoted_text,omitempty"`
	Attachments  []InboundAttachment `json:"attachments,omitempty"`
	Unsupported  bool                `json:"unsupported,omitempty"`
	Group        bool                `json:"group,omitempty"`
}
type Batch struct {
	Messages     []Message `json:"messages"`
	Cursor       string    `json:"cursor"`
	ServerTimeMS int64     `json:"server_time_ms,omitempty"`
}
type Poll struct {
	Auth    Auth              `json:"auth"`
	Cursor  string            `json:"cursor"`
	Options map[string]string `json:"options,omitempty"`
}
type Send struct {
	Auth    Auth              `json:"auth"`
	Message Message           `json:"message"`
	Key     string            `json:"key"`
	Text    string            `json:"text"`
	Image   *Image            `json:"image,omitempty"`
	File    *File             `json:"file,omitempty"`
	Options map[string]string `json:"options,omitempty"`
}

const (
	MaxImageBytes         int64 = 20 << 20
	MaxFileBytes          int64 = 30 << 20
	MaxVoiceBytes         int64 = 20 << 20
	MaxReplyAttachments         = 16
	MaxReplyImages              = MaxReplyAttachments
	MaxInboundAttachments       = 8
	MaxInboundSourceBytes       = 8192
)

// Download fetches an inbound attachment into a host-owned empty staging file.
// Bytes stay out of bounded stdio frames.
type Download struct {
	Auth       Auth              `json:"auth"`
	Message    Message           `json:"message"`
	Attachment InboundAttachment `json:"attachment"`
	Path       string            `json:"path"`
	MaxBytes   int64             `json:"max_bytes"`
	Options    map[string]string `json:"options,omitempty"`
}

type DownloadResult struct {
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	MimeType string `json:"mime_type,omitempty"`
	Name     string `json:"name,omitempty"`
}

// Image names a host-authorized immutable snapshot on the shared filesystem.
// Bytes stay out of bounded stdio frames. The plugin must verify size and digest
// before upload, and must not interpret model-authored paths or remote URLs.
type Image struct {
	Path     string `json:"path"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	MimeType string `json:"mime_type"`
}

// File carries the display name separately from the authorized snapshot path.
type File struct {
	Path     string `json:"path"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	MimeType string `json:"mime_type"`
	Name     string `json:"name"`
}

func ImageMIME(mime string) bool {
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

// ToolProgress contains host-authored labels and lifecycle state only. Raw
// arguments, tool output, errors and model-authored descriptions do not belong here.
type ToolProgress struct {
	RunID      string `json:"run_id"`
	ToolCallID string `json:"tool_call_id"`
	ToolName   string `json:"tool_name"`
	Phase      string `json:"phase"` // start or end
	Status     string `json:"status,omitempty"`
}

type Progress struct {
	Auth    Auth         `json:"auth"`
	Message Message      `json:"message"`
	Key     string       `json:"key"`
	Tool    ToolProgress `json:"tool"`
}

// The host keeps the opaque typing ticket in memory for one execution only.
// Supplying it explicitly lets a fresh feedback process cancel typing as well.
type Typing struct {
	Auth    Auth    `json:"auth"`
	Message Message `json:"message"`
	Ticket  string  `json:"ticket,omitempty"`
	Active  bool    `json:"active"`
}

type TypingResult struct {
	Sent   bool   `json:"sent"`
	Ticket string `json:"ticket,omitempty"`
}
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

var ErrAuthExpired = errors.New("channel authentication expired")

// ErrImageNotSent is only valid before any provider message-send attempt.
// It allows the host to deliver a failure notice without replaying the image.
var ErrImageNotSent = errors.New("image was not sent")

// These also apply only before attempting to send a provider message.
var ErrFileNotSent = errors.New("file was not sent")
var ErrUploadDenied = errors.New("provider denied attachment upload")

// Inbound attachment download failures.
var (
	ErrDownloadFailed     = errors.New("attachment download failed")
	ErrDownloadDenied     = errors.New("provider denied attachment download")
	ErrAttachmentTooLarge = errors.New("attachment exceeds size limit")
)

// These errors describe a definite provider rejection. Transport failures and
// ambiguous sends must retain the generic wire error.
var (
	ErrPermissionDenied   = errors.New("provider permission denied")
	ErrReplyUnavailable   = errors.New("original message unavailable")
	ErrRateLimited        = errors.New("provider rate limit reached")
	ErrInvalidCredentials = errors.New("invalid application credentials")
	ErrSendRejected       = errors.New("message was not sent")
)

// Only the code crosses the trust boundary on decode; never display an error
// message supplied by a plugin. Ordering preserves auth precedence for joins.
var knownErrors = []struct {
	code    int
	cause   error
	message string
}{
	{-32001, ErrAuthExpired, "authentication expired"},
	{-32002, ErrImageNotSent, "image was not sent"},
	{-32003, ErrPermissionDenied, "provider permission denied"},
	{-32004, ErrReplyUnavailable, "original message unavailable"},
	{-32005, ErrRateLimited, "provider rate limit reached"},
	{-32006, ErrInvalidCredentials, "invalid application credentials"},
	{-32007, ErrSendRejected, "message was not sent"},
	{-32008, ErrFileNotSent, "file was not sent"},
	{-32009, ErrUploadDenied, "attachment upload denied"},
	{-32010, ErrDownloadFailed, "attachment download failed"},
	{-32011, ErrDownloadDenied, "attachment download denied"},
	{-32012, ErrAttachmentTooLarge, "attachment exceeds size limit"},
}

func (e *Error) KnownCause() error {
	for _, item := range knownErrors {
		if item.code == e.Code {
			return item.cause
		}
	}
	return nil
}

func wireError(err error) *Error {
	for _, item := range knownErrors {
		if errors.Is(err, item.cause) {
			return &Error{Code: item.code, Message: item.message}
		}
	}
	return &Error{Code: -32000, Message: "channel operation failed"}
}

type Handler interface {
	Handle(context.Context, string, json.RawMessage) (any, error)
}

// Serve never writes diagnostic output or provider error bodies to stdout.
func Serve(ctx context.Context, in io.Reader, out io.Writer, handler Handler) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), MaxFrame)
	encoder := json.NewEncoder(out)
	for scanner.Scan() {
		var request Request
		if json.Unmarshal(scanner.Bytes(), &request) != nil || request.JSONRPC != "2.0" || request.ID == 0 {
			return errors.New("invalid channel request")
		}
		value, err := handler.Handle(ctx, request.Method, request.Params)
		response := Response{JSONRPC: "2.0", ID: request.ID}
		if err != nil {
			response.Error = wireError(err)
		} else {
			response.Result, err = json.Marshal(value)
			if err != nil || len(response.Result) > MaxFrame-256 {
				return errors.New("channel result exceeds protocol bounds")
			}
		}
		if err = encoder.Encode(response); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return scanner.Err()
}

func Decode(raw json.RawMessage, value any) error {
	if len(raw) > MaxFrame {
		return errors.New("oversized channel request")
	}
	return json.Unmarshal(raw, value)
}
