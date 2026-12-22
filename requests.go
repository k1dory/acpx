package acpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	acp "github.com/coder/acp-go-sdk"
)

// A headless client relays what an agent asks a person (a permission, a question) to wherever
// that person is, and their answer back. The agent's request stays open meanwhile: the client
// answers it when the reply comes (Pending), or on its own when nobody does in time.

// Request kinds.
const (
	RequestPermission = "permission" // session/request_permission: pick one of the agent's options
	RequestForm       = "form"       // elicitation/create, form mode: fill a JSON-schema form
	RequestURL        = "url"        // elicitation/create, url mode: open a link (an OAuth sign-in) and come back
)

// Request is what the agent asks, in a form a person's client can show without knowing ACP, in
// either of its versions.
type Request struct {
	ID   string `json:"request_id"`
	Kind string `json:"kind"`
	// SessionID is the session that asks: a subagent's own when it is the one asking.
	SessionID   string   `json:"session_id,omitempty"`
	ToolCallID  string   `json:"tool_call_id,omitempty"` // the tool call it is about
	Title       string   `json:"title,omitempty"`
	Message     string   `json:"message,omitempty"`
	Description string   `json:"description,omitempty"`
	Options     []Option `json:"options,omitempty"` // permission: the agent's choices
	// A permission's context: the tool and its kind (edit, execute, fetch…), its input as the
	// agent gave it (a command, a plan), and the text the tool call carries.
	ToolName string          `json:"tool_name,omitempty"`
	ToolKind string          `json:"tool_kind,omitempty"`
	RawInput json.RawMessage `json:"raw_input,omitempty"`
	Text     string          `json:"text,omitempty"`
	// Changes are the files the tool call would change; Patch their text when the agent gives it
	// as a patch (ACP v2). A person who allows an edit is to be shown them.
	Changes []Change `json:"changes,omitempty"`
	Patch   string   `json:"patch,omitempty"`
	// Command and Cwd: the command to be run, when the request is about one (ACP v2).
	Command string `json:"command,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	// Schema is a form's requested schema (JSON Schema, object of primitive properties), as the
	// agent sent it.
	Schema json.RawMessage `json:"schema,omitempty"`
	URL    string          `json:"url,omitempty"`
	// ElicitationID correlates a link question with the agent's elicitation/complete.
	ElicitationID string `json:"elicitation_id,omitempty"`
}

// Option is one of a permission's choices; Kind is allow_once, allow_always, reject_once,
// reject_always.
type Option struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// Reply is a person's answer: OptionID for a permission; Action (accept, decline, cancel) and,
// for an accepted form, Content.
type Reply struct {
	RequestID string         `json:"request_id"`
	OptionID  string         `json:"option_id,omitempty"`
	Action    string         `json:"action,omitempty"`
	Content   map[string]any `json:"content,omitempty"`
}

// Reply actions.
const (
	ActionAccept  = "accept"
	ActionDecline = "decline"
	ActionCancel  = "cancel"
)

// outcomeCancelled is the kind of a permission nobody chose an option for.
const outcomeCancelled = "cancelled"

// ParsePermission describes a session/request_permission (an SDK RequestPermissionRequest of
// either version, or its JSON) for a person. The tool call it carries is merged into calls, and
// the request tells all that is known of the call: an agent may send the diff in an update and
// only the call's id here.
func ParsePermission(calls *ToolCalls, request any) (Request, error) {
	b, err := wireJSON(request)
	if err != nil {
		return Request{}, err
	}
	var w struct {
		SessionID   string          `json:"sessionId"`
		ToolCall    json.RawMessage `json:"toolCall"` // v1
		Title       string          `json:"title"`    // v2, with the rest
		Description string          `json:"description"`
		Subject     struct {
			ToolCall   json.RawMessage `json:"toolCall"`
			Command    string          `json:"command"`
			Cwd        string          `json:"cwd"`
			ToolCallID string          `json:"toolCallId"`
		} `json:"subject"`
		Options []struct {
			ID   string `json:"optionId"`
			Name string `json:"name"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return Request{}, fmt.Errorf("acpx: permission request: %w", err)
	}
	r := Request{Kind: RequestPermission, SessionID: w.SessionID, Title: w.Title, Description: w.Description,
		ToolCallID: w.Subject.ToolCallID, Command: w.Subject.Command, Cwd: w.Subject.Cwd}
	for _, o := range w.Options {
		r.Options = append(r.Options, Option{ID: o.ID, Name: o.Name, Kind: optionKind(o.Kind, o.ID)})
	}
	raw := w.ToolCall
	if raw == nil {
		raw = w.Subject.ToolCall
	}
	var call ToolCall
	switch {
	case raw != nil:
		if call, err = calls.Merge(w.SessionID, raw); err != nil {
			return Request{}, err
		}
	case r.ToolCallID != "":
		call, _ = calls.Get(w.SessionID, r.ToolCallID)
	}
	if call.ID != "" {
		r.ToolCallID = call.ID
	}
	if r.Title == "" {
		r.Title = call.Title
	}
	r.ToolName, r.ToolKind, r.RawInput, r.Text = call.Name, call.Kind, call.RawInput, call.Text
	r.Changes, r.Patch = call.Changes, call.Patch
	return r, nil
}

// optionKind is an option's kind in the protocol's terms: CodeBuddy sends its own.
func optionKind(kind, id string) string {
	switch kind + ":" + id {
	case "allow:allow_once":
		return "allow_once"
	case "allow:allow_session":
		return "allow_always"
	case "reject:deny":
		return "reject_once"
	}
	return kind
}

// PermissionRequest describes a session/request_permission for a person from the request alone.
// Conn.PermissionRequest also knows what the call's updates said before it.
func PermissionRequest(p acp.RequestPermissionRequest) Request {
	return permissionRequest(NewToolCalls(1), p)
}

func permissionRequest(calls *ToolCalls, p acp.RequestPermissionRequest) Request {
	r, err := ParsePermission(calls, p)
	if err != nil { // a tool call without an id: the person can still answer the options
		r = Request{Kind: RequestPermission, SessionID: string(p.SessionId)}
		for _, o := range p.Options {
			r.Options = append(r.Options, Option{ID: string(o.OptionId), Name: o.Name, Kind: string(o.Kind)})
		}
	}
	return r
}

// Permission is the option a person's reply picks and its kind. A declined request picks the
// agent's reject_once option: the agent goes on without the operation. With no such option, and
// for a cancelled reply, no option is picked (optionID "", kind cancelled), which an agent may
// take for the end of its turn. A reply that does not fit the request is an error, and picks none.
func (r Request) Permission(reply Reply) (optionID, kind string, err error) {
	if reply.OptionID == "" {
		switch reply.Action {
		case ActionDecline:
			if i := slices.IndexFunc(r.Options, func(o Option) bool { return o.Kind == "reject_once" }); i >= 0 {
				return r.Options[i].ID, r.Options[i].Kind, nil
			}
			return "", outcomeCancelled, nil
		case ActionCancel:
			return "", outcomeCancelled, nil
		}
		return "", outcomeCancelled, errors.New("a permission is answered with option_id (or action decline / cancel)")
	}
	for _, o := range r.Options {
		if o.ID == reply.OptionID {
			return o.ID, o.Kind, nil
		}
	}
	return "", outcomeCancelled, fmt.Errorf("option %q is not one the request offers", reply.OptionID)
}

// PermissionResponse is Request.Permission as the answer to an ACP v1 agent.
func PermissionResponse(r Request, reply Reply) (resp acp.RequestPermissionResponse, kind string, err error) {
	id, kind, err := r.Permission(reply)
	if id == "" {
		return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{Cancelled: &acp.RequestPermissionOutcomeCancelled{Outcome: outcomeCancelled}}}, kind, err
	}
	return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{Selected: &acp.RequestPermissionOutcomeSelected{
		Outcome: "selected", OptionId: acp.PermissionOptionId(id)}}}, kind, nil
}

// ParseElicitation describes an elicitation/create (an SDK CreateElicitationRequest of either
// version, or its JSON) for a person. A mode other than form and url is an error: answer it with
// cancel.
func ParseElicitation(request any) (Request, error) {
	b, err := wireJSON(request)
	if err != nil {
		return Request{}, err
	}
	var w struct {
		Mode          string          `json:"mode"`
		SessionID     string          `json:"sessionId"`
		ToolCallID    string          `json:"toolCallId"`
		Message       string          `json:"message"`
		Schema        json.RawMessage `json:"requestedSchema"`
		URL           string          `json:"url"`
		ElicitationID string          `json:"elicitationId"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return Request{}, fmt.Errorf("acpx: elicitation: %w", err)
	}
	r := Request{SessionID: w.SessionID, ToolCallID: w.ToolCallID, Message: w.Message}
	switch w.Mode {
	case "form":
		r.Kind, r.Schema = RequestForm, w.Schema
	case "url":
		r.Kind, r.URL, r.ElicitationID = RequestURL, w.URL, w.ElicitationID
	default:
		return Request{}, fmt.Errorf("acpx: elicitation mode %q is neither form nor url", w.Mode)
	}
	return r, nil
}

// ElicitationRequest is ParseElicitation for an ACP v1 request.
func ElicitationRequest(p acp.CreateElicitationRequest) (Request, error) { return ParseElicitation(p) }

// Elicitation is the action a person's reply comes to, and an accepted form's content. An
// accepted form must give every required field, only fields the schema has, and values the
// field allows (CheckContent). A link question's accept is the person's consent to open the
// link; the agent says when the interaction completes (elicitation/complete). A reply that does
// not fit is an error, and comes to cancel.
func (r Request) Elicitation(reply Reply) (action string, content map[string]any, err error) {
	switch reply.Action {
	case ActionDecline, ActionCancel:
		return reply.Action, nil, nil
	case ActionAccept:
	default:
		return ActionCancel, nil, fmt.Errorf("an elicitation is answered with action accept, decline or cancel, not %q", reply.Action)
	}
	if r.Kind != RequestForm {
		return ActionAccept, nil, nil
	}
	if err := CheckContent(r.Schema, reply.Content); err != nil {
		return ActionCancel, nil, err
	}
	content = map[string]any{}
	for k, v := range reply.Content {
		if v != nil { // null is an absent field; the protocol has no null value
			content[k] = v
		}
	}
	return ActionAccept, content, nil
}

// ElicitationResponse is Request.Elicitation as the answer to an ACP v1 agent.
func ElicitationResponse(r Request, reply Reply) (acp.CreateElicitationResponse, error) {
	action, content, err := r.Elicitation(reply)
	switch action {
	case ActionDecline:
		return acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: ActionDecline}}, nil
	case ActionCancel:
		return CancelledElicitation(), err
	}
	accept := &acp.CreateElicitationAccept{Action: ActionAccept}
	if content != nil {
		b, err := json.Marshal(content)
		if err != nil {
			return CancelledElicitation(), err
		}
		if err := json.Unmarshal(b, &accept.Content); err != nil {
			return CancelledElicitation(), err
		}
	}
	return acp.CreateElicitationResponse{Accept: accept}, nil
}

// CancelledElicitation is the answer for a question nobody answered.
func CancelledElicitation() acp.CreateElicitationResponse {
	return acp.CreateElicitationResponse{Cancel: &acp.CreateElicitationCancel{Action: ActionCancel}}
}
