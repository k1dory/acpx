package acpx

import (
	"context"
	"encoding/json"
	"fmt"

	acp "github.com/coder/acp-go-sdk"
)

// SteerMethod is the steering extension of ACP v1 agents (claude-agent-acp, codex-acp): a message
// joins the turn in progress instead of waiting for it to end. ACP v2 needs none: a prompt may be
// sent at any time.
const SteerMethod = "_session/steering"

// SteerOutcome is what became of a steered message.
type SteerOutcome string

const (
	// SteerInjected: the message joined the turn in progress.
	SteerInjected SteerOutcome = "injected"
	// SteerPromptRequired: no turn was running; the message was not taken and is to be sent as a
	// prompt of its own.
	SteerPromptRequired SteerOutcome = "promptRequired"
	// SteerStartedNewTurn: the agent started a turn with the message itself (an agent that ignores
	// idleBehavior). Its end is not the end of any prompt the client sent.
	SteerStartedNewTurn SteerOutcome = "startedNewTurn"
)

// CanSteer reports whether the agent takes _session/steering (initialize _meta.steering.supported).
func (c *Conn) CanSteer() bool {
	var s struct {
		Supported bool `json:"supported"`
	}
	return c.Agent().Meta.Get("steering", &s) == nil && s.Supported
}

// Steer sends text, and any further content, into the turn in progress of a session. It asks the
// agent not to start a turn of its own when none is running (idleBehavior promptRequired), so the
// client keeps every turn a prompt it sent. An agent without steering (CanSteer false) is not
// asked: the result is SteerPromptRequired.
func (c *Conn) Steer(ctx context.Context, sessionID acp.SessionId, text string, more ...acp.ContentBlock) (SteerOutcome, error) {
	if err := c.subagents.Permit(SteerMethod, string(sessionID)); err != nil {
		return "", err
	}
	if !c.CanSteer() {
		return SteerPromptRequired, nil
	}
	raw, err := c.CallExtension(ctx, SteerMethod, map[string]any{
		"sessionId": sessionID,
		"prompt":    append([]acp.ContentBlock{acp.TextBlock(text)}, more...),
		"_meta":     map[string]any{"steering": map[string]any{"idleBehavior": "promptRequired"}},
	})
	if err != nil {
		return "", err
	}
	var resp struct {
		Outcome SteerOutcome `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("%s: %w", SteerMethod, err)
	}
	return resp.Outcome, nil
}
