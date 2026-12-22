package acpx

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func apply(t *testing.T, calls *ToolCalls, update string) ToolCall {
	t.Helper()
	c, ok, err := calls.Apply("s", json.RawMessage(update))
	if err != nil || !ok {
		t.Fatalf("%s: %v %v", update, ok, err)
	}
	return c
}

// The changes of a v1 diff: an agent that says in _meta what the two texts cannot is believed.
func TestV1Changes(t *testing.T) {
	c := apply(t, NewToolCalls(1), `{"sessionUpdate":"tool_call","toolCallId":"c","title":"Edit","kind":"edit","content":[
		{"type":"diff","path":"/w/new","newText":"a"},
		{"type":"diff","path":"/w/mod","oldText":"a","newText":"b"},
		{"type":"diff","path":"/w/emptied","oldText":"a","newText":""},
		{"type":"diff","path":"/w/gone","oldText":"a","newText":"","_meta":{"kind":"delete"}},
		{"type":"diff","path":"/w/to","oldText":"a","newText":"a","_meta":{"kind":"update","diff_git_patch":{"oldPath":"/w/from"}}},
		{"type":"diff","path":"/w/added","oldText":"","newText":"a","_meta":{"kind":"add","diff_git_patch":{"oldPath":"/dev/null"}}}]}`)
	want := []Change{
		{Operation: OpAdd, Path: "/w/new", NewText: ptr("a")},
		{Operation: OpModify, Path: "/w/mod", OldText: ptr("a"), NewText: ptr("b")},
		{Operation: OpModify, Path: "/w/emptied", OldText: ptr("a"), NewText: ptr("")},
		{Operation: OpDelete, Path: "/w/gone", OldText: ptr("a"), NewText: ptr("")},
		{Operation: OpMove, Path: "/w/to", OldPath: "/w/from", OldText: ptr("a"), NewText: ptr("a")},
		{Operation: OpAdd, Path: "/w/added", OldText: ptr(""), NewText: ptr("a")},
	}
	if !reflect.DeepEqual(c.Changes, want) {
		b, _ := json.Marshal(c.Changes)
		t.Fatalf("changes: %s", b)
	}
}

// A v2 diff gives its changes and one patch; content comes whole or by chunks; null clears.
func TestV2ToolCall(t *testing.T) {
	calls := NewToolCalls(2)
	c := apply(t, calls, `{"sessionUpdate":"tool_call_update","toolCallId":"c","name":"apply_patch","title":"Edit","status":"in_progress","capabilities":{"cancel":{}},"content":[
		{"type":"diff","changes":[{"operation":"move","oldPath":"/w/a","path":"/w/b"},{"operation":"delete","path":"/w/c"}],"patch":{"format":"git_patch","text":"diff --git x"}}]}`)
	if len(c.Changes) != 2 || c.Changes[0] != (Change{Operation: OpMove, Path: "/w/b", OldPath: "/w/a"}) || c.Patch != "diff --git x" || !c.CanCancel {
		t.Fatalf("diff: %+v", c)
	}
	c = apply(t, calls, `{"sessionUpdate":"tool_call_content_chunk","toolCallId":"c","content":{"type":"content","content":{"type":"text","text":"done"}}}`)
	if c.Text != "done" || len(c.Changes) != 2 {
		t.Fatalf("chunk: %+v", c)
	}
	c = apply(t, calls, `{"sessionUpdate":"tool_call_update","toolCallId":"c","title":null,"status":"completed","capabilities":null}`)
	if c.Title != "" || c.CanCancel || c.Name != "apply_patch" || len(c.Changes) != 2 {
		t.Fatalf("null: %+v", c)
	}
	// In v1 null says nothing.
	v1 := NewToolCalls(1)
	apply(t, v1, `{"sessionUpdate":"tool_call","toolCallId":"c","title":"Edit","content":[{"type":"diff","path":"/a","newText":"x"}]}`)
	if c = apply(t, v1, `{"sessionUpdate":"tool_call_update","toolCallId":"c","title":null,"content":null}`); c.Title != "Edit" || len(c.Changes) != 1 {
		t.Fatalf("v1 null: %+v", c)
	}
}

// A permission request that only names its call is shown with the diff an update brought before;
// what it does say changes the call.
func TestPermissionShowsTheCallsDiff(t *testing.T) {
	calls := NewToolCalls(1)
	apply(t, calls, `{"sessionUpdate":"tool_call","toolCallId":"c","title":"Edit a","kind":"edit","rawInput":{"path":"/w/a"},"content":[{"type":"diff","path":"/w/a","oldText":"1","newText":"2"}]}`)
	r, err := ParsePermission(calls, json.RawMessage(`{"sessionId":"s","toolCall":{"toolCallId":"c","status":"pending"},"options":[{"optionId":"allow_session","name":"Allow","kind":"allow"},{"optionId":"deny","name":"No","kind":"reject"}]}`))
	if err != nil || r.Title != "Edit a" || r.ToolKind != "edit" || len(r.Changes) != 1 || *r.Changes[0].NewText != "2" || !strings.Contains(string(r.RawInput), "/w/a") {
		t.Fatalf("request: %+v %v", r, err)
	}
	// CodeBuddy's own kinds.
	if r.Options[0].Kind != "allow_always" || r.Options[1].Kind != "reject_once" {
		t.Fatalf("kinds: %+v", r.Options)
	}
	// The same id in another session is another call.
	if r, _ = ParsePermission(calls, json.RawMessage(`{"sessionId":"child","toolCall":{"toolCallId":"c"},"options":[]}`)); r.Title != "" || r.Changes != nil {
		t.Fatalf("other session: %+v", r)
	}
	// v2: a command, with no tool call.
	r, err = ParsePermission(NewToolCalls(2), json.RawMessage(`{"sessionId":"s","title":"Run tests?","description":"In the repo","subject":{"type":"command","command":"go test","cwd":"/w"},"options":[]}`))
	if err != nil || r.Title != "Run tests?" || r.Description != "In the repo" || r.Command != "go test" || r.Cwd != "/w" {
		t.Fatalf("command: %+v %v", r, err)
	}
}

// The calls kept for a session are bounded, and those still running are kept the longest.
func TestToolCallsAreBounded(t *testing.T) {
	calls := NewToolCalls(1)
	apply(t, calls, `{"sessionUpdate":"tool_call","toolCallId":"running","title":"r","status":"in_progress"}`)
	for i := range maxToolCalls + 10 {
		apply(t, calls, fmt.Sprintf(`{"sessionUpdate":"tool_call","toolCallId":"c%d","title":"t","status":"completed"}`, i))
	}
	if n := len(calls.sessions["s"].calls); n != maxToolCalls || n != len(calls.sessions["s"].order) {
		t.Fatalf("kept %d", n)
	}
	if _, ok := calls.Get("s", "running"); !ok {
		t.Fatal("the running call was dropped")
	}
	calls.Forget("s")
	if _, ok := calls.Get("s", "running"); ok {
		t.Fatal("kept after Forget")
	}
	if _, _, err := calls.Apply("s", json.RawMessage(`{"sessionUpdate":"tool_call","title":"t"}`)); err == nil {
		t.Fatal("a call without an id")
	}
}
