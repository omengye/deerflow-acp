// Package hosttool describes host capabilities before an engine binds them
// to a particular model, execution scope and approval broker.
package hosttool

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

type Spec struct {
	Name        string             `json:"name"`
	Description string             `json:"description,omitempty"`
	InputSchema *jsonschema.Schema `json:"inputSchema,omitempty"`
	Metadata    map[string]any     `json:"metadata,omitempty"`
}

type Tool interface {
	Info(context.Context) (*Spec, error)
}

// Run receives the original validated argument bytes from the host grant.
type TextTool interface {
	Tool
	Run(context.Context, string) (string, error)
}

// ContentTool returns ordered host text, inline images or asset references.
// The host stages untrusted image data before any reference is published.
type ContentTool interface {
	Tool
	RunContent(context.Context, string) ([]harness.Content, error)
}

// ContentError preserves a provider's terminal error result while keeping
// the tool failure distinct from a transport failure with uncertain effects.
type ContentError interface {
	error
	ToolContent() []harness.Content
}
