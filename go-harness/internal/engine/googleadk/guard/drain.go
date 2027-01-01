package guard

import (
	"google.golang.org/adk/v2/agent"
	"google.golang.org/genai"
)

// ResumeModel runs as BeforeRun only when the host has released a suspended
// model call. A nil user message bypasses ADK's OnUserMessage callback. Bind
// the native session for steering without accepting any confirmation grant.
func (g *Guard) ResumeModel(ctx agent.InvocationContext) (*genai.Content, error) {
	return g.ingress(ctx, nil)
}
