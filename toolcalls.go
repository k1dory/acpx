package acpx

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
)

// File operations of a Change.
const (
	OpAdd    = "add"
	OpModify = "modify"
	OpDelete = "delete"
	OpMove   = "move"
	OpCopy   = "copy"
)

// Change is one file a tool call changes.
type Change struct {
	Operation string `json:"operation"`
	Path      string `json:"path"`
	OldPath   string `json:"old_path,omitempty"` // move, copy
	// OldText and NewText are the file's text before and after, when the agent gives them (ACP
	// v1). ACP v2 gives a patch for all the changes instead (ToolCall.Patch).
	OldText *string `json:"old_text,omitempty"`
	NewText *string `json:"new_text,omitempty"`
}

// ToolCall is a tool call as the agent's updates left it, in either protocol version.
type ToolCall struct {
	SessionID string          `json:"session_id"`
	ID        string          `json:"tool_call_id"`
	Name      string          `json:"name,omitempty"` // the tool's programmatic name
	Title     string          `json:"title,omitempty"`
	Kind      string          `json:"kind,omitempty"`
	Status    string          `json:"status,omitempty"`
	RawInput  json.RawMessage `json:"raw_input,omitempty"`
	Text      string          `json:"text,omitempty"`
	Changes   []Change        `json:"changes,omitempty"`
	// Patch is the changes as text in Git's patch format with absolute paths (ACP v2).
	Patch string `json:"patch,omitempty"`
	// Sessions are the child sessions the call works on.
	Sessions []string `json:"sessions,omitempty"`
	// CanCancel: the call takes tool_call/cancel now (ACP v2).
	CanCancel bool `json:"can_cancel,omitempty"`
}

func (t ToolCall) finished() bool {
	return t.Status == "completed" || t.Status == "failed" || t.Status == "cancelled"
}

// maxToolCalls bounds the calls kept for one session: past it the oldest finished call goes, or
// the oldest when none has finished.
const maxToolCalls = 256

// ToolCalls keeps each session's tool calls as their updates change them. An agent describes a
// call once and then sends only what changed; a permission request may name the call and nothing
// else, its diff having come in an update before it. It is safe for concurrent use.
type ToolCalls struct {
	nullClears bool
	mu         sync.Mutex
	sessions   map[string]*sessionCalls
}

type sessionCalls struct {
	order []string
	calls map[string]*ToolCall
}

// NewToolCalls is an empty set for one connection. protocol is its ACP version: null in a tool
// call's field leaves it unchanged in version 1 and clears it from version 2 on.
func NewToolCalls(protocol int) *ToolCalls {
	return &ToolCalls{nullClears: protocol >= 2, sessions: map[string]*sessionCalls{}}
}

type wireToolCall struct {
	ID           string                    `json:"toolCallId"`
	Name         patch[string]             `json:"name"`
	Title        patch[string]             `json:"title"`
	Kind         patch[string]             `json:"kind"`
	Status       patch[string]             `json:"status"`
	RawInput     patch[json.RawMessage]    `json:"rawInput"`
	Content      patch[[]wireContent]      `json:"content"`
	Capabilities patch[wireCallCapability] `json:"capabilities"`
}

type wireCallCapability struct {
	Cancel *struct{} `json:"cancel"`
}

type wireContent struct {
	Type    string `json:"type"`
	Content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	SessionID string `json:"sessionId"`
	// A v1 diff.
	Path    string  `json:"path"`
	OldText *string `json:"oldText"`
	NewText *string `json:"newText"`
	Meta    struct {
		Kind  string `json:"kind"`
		Patch struct {
			OldPath string `json:"oldPath"`
		} `json:"diff_git_patch"`
	} `json:"_meta"`
	// A v2 diff.
	Changes []struct {
		Operation string `json:"operation"`
		Path      string `json:"path"`
		OldPath   string `json:"oldPath"`
	} `json:"changes"`
	Patch *struct {
		Text string `json:"text"`
	} `json:"patch"`
}

// Apply takes one session update (an SDK SessionUpdate of either version, or its JSON). ok is
// false for an update that is not about a tool call.
func (t *ToolCalls) Apply(sessionID string, update any) (call ToolCall, ok bool, err error) {
	b, err := wireJSON(update)
	if err != nil {
		return ToolCall{}, false, err
	}
	switch updateKind(b) {
	case "tool_call", "tool_call_update":
		call, err = t.merge(sessionID, b)
		return call, err == nil, err
	case "tool_call_content_chunk":
		var c struct {
			ID      string      `json:"toolCallId"`
			Content wireContent `json:"content"`
		}
		if err := json.Unmarshal(b, &c); err != nil {
			return ToolCall{}, false, err
		}
		if c.ID == "" {
			return ToolCall{}, false, errNoToolCallID
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		tc := t.callLocked(sessionID, c.ID)
		tc.addContent(c.Content)
		return tc.clone(), true, nil
	}
	return ToolCall{}, false, nil
}

// Merge takes the tool call a permission request carries: its fields change the stored call like
// an update's do. The result is the whole call.
func (t *ToolCalls) Merge(sessionID string, toolCall any) (ToolCall, error) {
	b, err := wireJSON(toolCall)
	if err != nil {
		return ToolCall{}, err
	}
	return t.merge(sessionID, b)
}

var errNoToolCallID = errors.New("acpx: tool call without an id")

func (t *ToolCalls) merge(sessionID string, b []byte) (ToolCall, error) {
	var w wireToolCall
	if err := json.Unmarshal(b, &w); err != nil {
		return ToolCall{}, err
	}
	if w.ID == "" {
		return ToolCall{}, errNoToolCallID
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	tc := t.callLocked(sessionID, w.ID)
	w.Name.apply(&tc.Name, t.nullClears)
	w.Title.apply(&tc.Title, t.nullClears)
	w.Kind.apply(&tc.Kind, t.nullClears)
	w.Status.apply(&tc.Status, t.nullClears)
	w.RawInput.apply(&tc.RawInput, t.nullClears)
	if w.Capabilities.set {
		tc.CanCancel = w.Capabilities.value.Cancel != nil
	}
	if w.Content.set && (!w.Content.null || t.nullClears) {
		tc.Text, tc.Changes, tc.Patch, tc.Sessions = "", nil, "", nil
		for _, c := range w.Content.value {
			tc.addContent(c)
		}
	}
	return tc.clone(), nil
}

func (t *ToolCalls) callLocked(sessionID, id string) *ToolCall {
	s := t.sessions[sessionID]
	if s == nil {
		s = &sessionCalls{calls: map[string]*ToolCall{}}
		t.sessions[sessionID] = s
	}
	if tc := s.calls[id]; tc != nil {
		return tc
	}
	if len(s.order) >= maxToolCalls {
		drop := max(0, slices.IndexFunc(s.order, func(id string) bool { return s.calls[id].finished() }))
		delete(s.calls, s.order[drop])
		s.order = slices.Delete(s.order, drop, drop+1)
	}
	tc := &ToolCall{SessionID: sessionID, ID: id}
	s.calls[id] = tc
	s.order = append(s.order, id)
	return tc
}

func (t *ToolCall) addContent(c wireContent) {
	switch c.Type {
	case "content":
		if c.Content.Type == "text" && c.Content.Text != "" {
			if t.Text != "" {
				t.Text += "\n\n"
			}
			t.Text += c.Content.Text
		}
	case "session":
		if c.SessionID != "" {
			t.Sessions = append(t.Sessions, c.SessionID)
		}
	case "diff":
		if c.Path != "" { // v1
			t.Changes = append(t.Changes, c.v1Change())
		}
		for _, ch := range c.Changes {
			t.Changes = append(t.Changes, Change{Operation: ch.Operation, Path: ch.Path, OldPath: ch.OldPath})
		}
		if c.Patch != nil && c.Patch.Text != "" {
			if t.Patch != "" && !strings.HasSuffix(t.Patch, "\n") {
				t.Patch += "\n"
			}
			t.Patch += c.Patch.Text
		}
	}
}

// v1Change reads a v1 diff. The protocol has a path and two texts, which cannot tell a deleted
// file from an emptied one, nor a rename: codex-acp says those in _meta (kind, and the old path
// of the Git patch). Without it a diff with no old text is a new file.
func (c wireContent) v1Change() Change {
	ch := Change{Operation: OpModify, Path: c.Path, OldText: c.OldText, NewText: c.NewText}
	switch {
	case c.Meta.Kind == "delete":
		ch.Operation = OpDelete
	case c.Meta.Kind == "add", c.Meta.Kind == "" && c.OldText == nil:
		ch.Operation = OpAdd
	}
	if old := c.Meta.Patch.OldPath; old != "" && old != "/dev/null" && old != c.Path && ch.Operation == OpModify {
		ch.Operation, ch.OldPath = OpMove, old
	}
	return ch
}

func (t *ToolCall) clone() ToolCall {
	out := *t
	out.Changes = slices.Clone(t.Changes)
	out.Sessions = slices.Clone(t.Sessions)
	return out
}

// Get is a tool call as it is now.
func (t *ToolCalls) Get(sessionID, id string) (ToolCall, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := t.sessions[sessionID]; s != nil {
		if tc := s.calls[id]; tc != nil {
			return tc.clone(), true
		}
	}
	return ToolCall{}, false
}

// Forget drops the calls of sessions that ended.
func (t *ToolCalls) Forget(sessionIDs ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range sessionIDs {
		delete(t.sessions, id)
	}
}
