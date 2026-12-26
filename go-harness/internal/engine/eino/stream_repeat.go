package eino

import (
	"github.com/cloudwego/eino/schema"
	"github.com/omengye/deerflow-acp/go-harness/harness"
)

const (
	toolRepeatChars = 16 << 10
	toolMaxPeriod   = 256
	toolCheckStep   = 1024
	maxGuardedCalls = 64

	reasoningWindow      = 32 << 10
	reasoningRepeatBytes = 4000
	reasoningCheckStep   = 512
)

// A bounded suffix, checked on fixed strides even when a single delta is huge.
// A Z scan on the reversed suffix finds exact copies for every possible period
// in linear time, with no hash collisions or allocations per candidate.
type repeatTail[T byte | rune] struct {
	data    []T
	pending int
	z       []int
}

func (t *repeatTail[T]) repeated(minimum, maxPeriod int) bool {
	n := len(t.data)
	if n < minimum {
		return false
	}
	limit := min(maxPeriod, n/4)
	if len(t.z) <= limit {
		t.z = make([]int, maxPeriod+1)
	}
	left, right := 0, 0
	for p := 1; p <= limit; p++ {
		matched := 0
		if p < right {
			matched = min(right-p, t.z[p-left])
		}
		need := max(minimum, 4*p) - p
		for matched < need && t.data[n-1-matched] == t.data[n-1-p-matched] {
			matched++
		}
		if matched >= need {
			return true
		}
		t.z[p] = matched
		if p+matched > right {
			left, right = p, p+matched
		}
	}
	return false
}

func (t *repeatTail[T]) push(value T, window, step, minimum, period int) bool {
	if len(t.data) == window+step {
		copy(t.data, t.data[step:])
		t.data = t.data[:window]
	}
	t.data = append(t.data, value)
	t.pending++
	if t.pending < step {
		return false
	}
	t.pending = 0
	return t.repeated(minimum, period)
}

type toolTail struct {
	id   string
	tail repeatTail[rune]
}

type streamRepeats struct {
	tools     map[int]*toolTail
	reasoning repeatTail[byte]
}

func (g *streamRepeats) tool(index int, id, delta string) error {
	if g.tools == nil {
		g.tools = make(map[int]*toolTail)
	}
	state := g.tools[index]
	if state == nil {
		if len(g.tools) >= maxGuardedCalls {
			return nil
		}
		state = &toolTail{}
		g.tools[index] = state
	}
	if id != "" && id != state.id {
		if state.id != "" {
			state.tail = repeatTail[rune]{}
		}
		state.id = id
	}
	for _, r := range delta {
		if state.tail.push(r, toolRepeatChars, toolCheckStep, toolRepeatChars, toolMaxPeriod) {
			return harness.StopToolInputLoop
		}
	}
	return nil
}

func (g *streamRepeats) reason(delta string) error {
	for i := 0; i < len(delta); i++ {
		if g.reasoning.push(delta[i], reasoningWindow, reasoningCheckStep, reasoningRepeatBytes, reasoningWindow/4) {
			return harness.StopReasoningLoop
		}
	}
	return nil
}

// Also check a partial stride at termination. Responses can omit argument
// deltas entirely, so validate each authoritative final call independently.
func (g *streamRepeats) finish() error {
	if g.reasoning.pending > 0 && g.reasoning.repeated(reasoningRepeatBytes, reasoningWindow/4) {
		return harness.StopReasoningLoop
	}
	for _, state := range g.tools {
		if state.tail.pending > 0 && state.tail.repeated(toolRepeatChars, toolMaxPeriod) {
			return harness.StopToolInputLoop
		}
	}
	return nil
}

func (g *streamRepeats) calls(calls []schema.ToolCall) error {
	for i, call := range calls {
		index := i
		if call.Index != nil {
			index = *call.Index
		} else if call.ID != "" {
			// Some compatible streams omit index but retain id on each
			// fragment. Reuse its slot even if the batch order changes.
			for slot, state := range g.tools {
				if state.id == call.ID {
					index = slot
					break
				}
			}
			if previous := g.tools[index]; previous != nil && previous.id != "" && previous.id != call.ID {
				for index = 0; index < maxGuardedCalls && g.tools[index] != nil; index++ {
				}
				if index == maxGuardedCalls {
					continue
				}
			}
		}
		if err := g.tool(index, call.ID, call.Function.Arguments); err != nil {
			return err
		}
	}
	return nil
}
