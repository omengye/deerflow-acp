package eino

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

const coverageKey = "deerflow_tool_coverage_v1"
const cleanedKey = "deerflow_tool_cleaned_v1"
const snapshotKey = "deerflow_snapshot_id_v1"

var snapshotHeader = regexp.MustCompile(`^\[Tool output: ([0-9]+) UTF-8 bytes; session snapshot "([a-zA-Z0-9_.:-]{1,128})"`)

func snapshotID(text string) string {
	match := snapshotHeader.FindStringSubmatch(text)
	if match != nil {
		return match[2]
	}
	return ""
}

func copyExtra(m *schema.Message) *schema.Message {
	clone := *m
	clone.Extra = make(map[string]any, len(m.Extra)+1)
	for k, v := range m.Extra {
		clone.Extra[k] = v
	}
	return &clone
}

// Visible byte ranges are half-open offsets in the tool result, never a
// statement about the file, API or dataset the tool read.
func readCoverage(text string, removed bool, name string) string {
	total, visible := len(text), fmt.Sprintf("[0,%d)", len(text))
	snapshot := "none"
	extent := sourceExtent(name, text)
	if match := snapshotHeader.FindStringSubmatch(text); match != nil {
		total, _ = strconv.Atoi(match[1])
		line, _, _ := strings.Cut(text, "\n")
		snapshot = match[2]
		visible = "partial"
		if _, suffix, ok := strings.Cut(line, " Source extent "); ok {
			if value, _, ok := strings.Cut(suffix, "; coverage "); ok && len(value) < 64 {
				extent = value
			}
		}
		if _, rest, ok := strings.Cut(line, "; coverage "); ok {
			visible, _, _ = strings.Cut(rest, "]")
			visible, _, _ = strings.Cut(visible, "; commandDigest=")
		}
		if strings.Contains(line, "keeps only") {
			snapshot += "(partial)"
		}
	}
	if removed {
		visible = "none"
	}
	return fmt.Sprintf("result=%d bytes source=%s snapshot=%s visible=%s", total, extent, snapshot, visible)
}
func cleanObservation(m *schema.Message, summary bool) *schema.Message {
	clone := copyExtra(m)
	if m.Extra[cleanedKey] == true {
		return m
	}
	clone.Extra[coverageKey] = readCoverage(m.Content, true, m.ToolName)
	clone.Extra[cleanedKey] = true
	reason := "older read removed in batch"
	if summary {
		reason = "earlier read summarized in conversation_summary"
	}
	clone.Content = "[" + reason + "; " + clone.Extra[coverageKey].(string) + ". Repeat the read if exact text is needed.]"
	if id := snapshotID(m.Content); id != "" {
		clone.Extra[snapshotKey] = id
		clone.Content += " [Use read_tool_output id=" + strconv.Quote(id) + " if still available.]"
	}
	return clone
}

// Apply a single prefix change only after enough observations accumulate.
// Leave the most recent three read results and all effect receipts untouched.
func batchObservations(input []*schema.Message) ([]*schema.Message, bool) {
	var eligible []int
	var output []*schema.Message
	names := map[string]string{}
	for i, m := range input {
		if m == nil {
			continue
		}
		for _, call := range m.ToolCalls {
			names[call.ID] = call.Function.Name
		}
		if m.Role != schema.Tool || m.Extra[cleanedKey] != nil || m.Content == "" || len(m.MultiContent)+len(m.UserInputMultiContent)+len(m.AssistantGenMultiContent) != 0 {
			continue
		}
		if m.Extra[coverageKey] == nil {
			if output == nil {
				output = append([]*schema.Message(nil), input...)
			}
			clone := copyExtra(m)
			if clone.ToolName == "" {
				clone.ToolName = names[m.ToolCallID]
			}
			clone.Extra[coverageKey] = readCoverage(m.Content, false, clone.ToolName)
			output[i] = clone
		}
		name, paired := names[m.ToolCallID]
		if paired && (name == m.ToolName || m.ToolName == "") && safeCompactionReadTool(name) && !failedToolObservation(m.Content) && !strings.HasPrefix(m.Content, "Not executed.") && len(m.Content) > 512 {
			eligible = append(eligible, i)
		}
	}
	if output == nil {
		output = input
	}
	if len(eligible) < 7 || envDisabled("DEERFLOW_MODEL_BATCH_CLEANUP") {
		return output, false
	}
	batch := eligible[:len(eligible)-3]
	n := 0
	for _, i := range batch {
		n += len(input[i].Content)
	}
	if n < 12<<10 {
		return output, false
	}
	output = append([]*schema.Message(nil), output...)
	for _, i := range batch {
		output[i] = cleanObservation(input[i], false)
	}
	return output, true
}

const compactionBaselineKey = "deerflow_compaction_baseline_v1"

type compactionBaseline struct {
	Model                string
	Before, Fixed, After int64
	Retained             int
}

func fixedOverhead(state *adk.ChatModelAgentState) int64 {
	var system []*schema.Message
	for _, m := range state.Messages {
		if m != nil && m.Role == schema.System {
			system = append(system, m)
		}
	}
	n, _ := estimateModelTokens(system, state.ToolInfos)
	return n
}
func (g *guardedCompaction) pause(state *adk.ChatModelAgentState) bool {
	// Count from the beginning of non-system history. A model or schema
	// change invalidates comparisons; a forced overflow never calls pause.
	start := 0
	for start < len(state.Messages) && state.Messages[start] != nil && state.Messages[start].Role == schema.System {
		start++
	}
	if start == len(state.Messages) || state.Messages[start] == nil {
		return false
	}
	v, _ := state.Messages[start].Extra[compactionBaselineKey].(string)
	var base compactionBaseline
	if v == "" || json.Unmarshal([]byte(v), &base) != nil || base.Model != g.model || base.Retained < 1 || base.Fixed != fixedOverhead(state) {
		return false
	}
	next := start + base.Retained
	if next < start || next >= len(state.Messages) {
		return false
	}
	msg := state.Messages[next]
	if msg == nil || msg.Role != schema.Assistant || msg.ResponseMeta == nil || msg.ResponseMeta.Usage == nil {
		return false
	}
	observed := int64(msg.ResponseMeta.Usage.PromptTokens)
	if observed <= 0 {
		return false
	}
	// Scale the pre-compaction estimate into the same units as actual usage.
	before := base.Before
	if base.After > 0 {
		before = before * observed / base.After
	}
	if before-observed > max(int64(512), (before-base.Fixed)/5) {
		return false
	}
	growth, err := estimateModelTokens(state.Messages[next:], nil)
	return err == nil && growth < max(int64(1024), (observed-base.Fixed)/5)
}
func stampBaseline(ctx context.Context, original, result []*schema.Message) {
	info, ok := ctx.Value(compactionBaselineKeyType{}).(baselineContext)
	if !ok {
		return
	}
	for i, m := range result {
		if m == nil || m.Extra[handoffKey] == nil {
			continue
		}
		before, _ := estimateModelTokens(original, info.tools)
		after, _ := estimateModelTokens(result, info.tools)
		raw, _ := json.Marshal(compactionBaseline{info.name, before, info.fixed, after, len(result) - i})
		m.Extra[compactionBaselineKey] = string(raw)
		return
	}
}

type compactionBaselineKeyType struct{}
type baselineContext struct {
	name  string
	fixed int64
	tools []*schema.ToolInfo
}
