package eino

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Wrap only the host-reserved task tool, after policy filtering. The original
// arguments, including the packet, remain the identity for approval and resume.
type delegatedTask struct {
	tool.InvokableTool
	info *schema.ToolInfo
}
type taskPacket struct {
	Handoff *harness.Delegation `json:"handoff,omitempty" jsonschema_description:"Optional child target, constraints, acceptance checks and references. The returned report is unverified task data."`
}

func withDelegation(t tool.InvokableTool, info *schema.ToolInfo) (tool.BaseTool, error) {
	if _, ok := t.(*delegatedTask); ok {
		return t, nil
	}
	packet, err := utils.GoStruct2ToolInfo[taskPacket]("handoff", "")
	if err != nil {
		return nil, err
	}
	extra, err := packet.ToJSONSchema()
	if err != nil {
		return nil, err
	}
	params, err := info.ToJSONSchema()
	if err != nil {
		return nil, err
	}
	if params == nil || params.Properties == nil {
		return t, nil
	}
	// Deep copy the schema before extending it. ADK tools may be shared.
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	params = nil
	if err = json.Unmarshal(raw, &params); err != nil {
		return nil, err
	}
	field, ok := extra.Properties.Get("handoff")
	if !ok {
		return nil, harness.ErrInvalidInput
	}
	params.Properties.Set("handoff", field)
	extended := *info
	extended.ParamsOneOf = schema.NewParamsOneOfByJSONSchema(params)
	return &delegatedTask{t, &extended}, nil
}
func (t *delegatedTask) Info(context.Context) (*schema.ToolInfo, error) { return t.info, nil }
func (t *delegatedTask) InvokableRun(ctx context.Context, raw string, opts ...tool.Option) (string, error) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return "", harness.MarkToolNotExecuted(harness.ErrInvalidInput)
	}
	if _, ok := args["handoff"]; !ok {
		return t.InvokableTool.InvokableRun(ctx, raw, opts...)
	}
	var packet harness.Delegation
	var prompt string
	decoder := json.NewDecoder(strings.NewReader(string(args["handoff"])))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&packet) != nil || json.Unmarshal(args["prompt"], &prompt) != nil || strings.TrimSpace(prompt) == "" {
		return "", harness.MarkToolNotExecuted(harness.ErrInvalidInput)
	}
	enriched, err := packet.Instruction(prompt)
	if err != nil {
		return "", harness.MarkToolNotExecuted(err)
	}
	delete(args, "handoff")
	args["prompt"], _ = json.Marshal(enriched)
	data, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	result, err := t.InvokableTool.InvokableRun(ctx, string(data), opts...)
	if err != nil {
		return result, err
	}
	return harness.FormatDelegationReport(result), nil
}
