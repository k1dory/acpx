package acpx

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func announce(t *testing.T, s *Subagents, parent, fields string) Subagent {
	t.Helper()
	n, ok, err := s.Apply(parent, json.RawMessage(`{"sessionUpdate":"subagent_update",`+fields+`}`))
	if err != nil || !ok {
		t.Fatalf("%s: %v %v", fields, ok, err)
	}
	return n
}

func ids(list []Subagent) string {
	var out []string
	for _, n := range list {
		out = append(out, n.SessionID)
	}
	return strings.Join(out, ",")
}

// The tree follows the updates: absent leaves a field, null clears it; a child's child is under
// it; what would break the tree changes nothing.
func TestSubagentTree(t *testing.T) {
	s := NewSubagents()
	announce(t, s, "root", `"sessionId":"a","title":"Explore","capabilities":{"cancel":{}},"state":{"state":"running"}`)
	announce(t, s, "a", `"sessionId":"a1","title":"Deeper"`)
	announce(t, s, "root", `"sessionId":"b"`)
	n := announce(t, s, "root", `"sessionId":"a","description":"reads the code"`)
	if n.Title != "Explore" || n.Description != "reads the code" || !n.CanCancel || n.State.Activity != StateRunning {
		t.Fatalf("patched: %+v", n)
	}
	if n = announce(t, s, "root", `"sessionId":"a","title":null,"capabilities":null,"state":{"state":"idle","stopReason":"error","error":{"code":-1,"message":"boom"}}`); n.Title != "" || n.CanCancel || n.State.StopReason != "error" || n.State.Error.Message != "boom" {
		t.Fatalf("cleared: %+v", n)
	}
	if ids(s.Children("root")) != "a,b" || ids(s.Descendants("root")) != "a,b,a1" || s.Root("a1") != "root" || s.Root("other") != "other" {
		t.Fatalf("tree: %s / %s / %s", ids(s.Children("root")), ids(s.Descendants("root")), s.Root("a1"))
	}
	for _, bad := range [][2]string{
		{"b", `"sessionId":"a"`},       // a second parent
		{"a1", `"sessionId":"root"`},   // a cycle
		{"root", `"sessionId":"root"`}, // itself
		{"root", `"title":"nameless"`}, // no id
		{"root", `"sessionId":"a","title":5`},
	} {
		if _, ok, err := s.Apply(bad[0], json.RawMessage(`{"sessionUpdate":"subagent_update",`+bad[1]+`}`)); ok || err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if ids(s.Descendants("root")) != "a,b,a1" {
		t.Fatalf("after bad updates: %s", ids(s.Descendants("root")))
	}
	if gone := s.Forget("a"); strings.Join(gone, ",") != "a,a1" || ids(s.Descendants("root")) != "b" {
		t.Fatalf("forget: %v", gone)
	}
}

func TestSubagentDirectories(t *testing.T) {
	s := NewSubagents()
	announce(t, s, "root", `"sessionId":"a","cwd":"/a"`)
	announce(t, s, "a", `"sessionId":"a1","additionalDirectories":[]`)
	announce(t, s, "a1", `"sessionId":"a2"`)
	for id, want := range map[string]struct {
		cwd string
		add []string
	}{"root": {"/r", []string{"/x"}}, "a": {"/a", []string{"/x"}}, "a1": {"/a", []string{}}, "a2": {"/a", []string{}}} {
		cwd, add := s.Directories(id, "/r", []string{"/x"})
		if cwd != want.cwd || len(add) != len(want.add) || (len(add) > 0 && !reflect.DeepEqual(add, want.add)) {
			t.Errorf("%s: %s %v", id, cwd, add)
		}
	}
}

// A child takes session/cancel while it says so, and no other request of a session's.
func TestSubagentPermit(t *testing.T) {
	s := NewSubagents()
	announce(t, s, "root", `"sessionId":"a","capabilities":{"cancel":{}}`)
	announce(t, s, "root", `"sessionId":"b"`)
	for _, m := range []string{"session/prompt", "session/load", "session/resume", "session/close", "session/delete", "session/set_mode", "session/anything_new", SteerMethod} {
		if err := s.Permit(m, "a"); !errors.Is(err, ErrChildSession) {
			t.Errorf("%s: %v", m, err)
		}
		if err := s.Permit(m, "root"); err != nil {
			t.Errorf("%s of the root: %v", m, err)
		}
	}
	if s.Permit("session/cancel", "a") != nil || s.Permit("session/cancel", "b") == nil || s.Permit("tool_call/cancel", "b") != nil {
		t.Fatal("cancel")
	}
	s.Disconnected()
	if n, _ := s.Get("a"); s.Permit("session/cancel", "a") == nil || !reflect.DeepEqual(n.State, State{}) {
		t.Fatal("still confirmed after the connection ended")
	}
}

// What a replay says of a child's state is history; what comes after it, or after a
// replay_complete, is current. A failed request leaves nothing confirmed.
func TestSubagentReplay(t *testing.T) {
	running := `"sessionId":"a","title":"A","capabilities":{"cancel":{}},"state":{"state":"running"}`
	confirmed := func(s *Subagents) bool { n, _ := s.Get("a"); return n.CanCancel && n.State.Activity == StateRunning }
	s := NewSubagents()
	announce(t, s, "root", running)
	done := reopened(t, s, true)
	if confirmed(s) {
		t.Fatal("kept over a load")
	}
	if n := announce(t, s, "root", running); n.Title != "A" || confirmed(s) {
		t.Fatal("history taken for current")
	}
	if _, _, err := s.Apply("root", json.RawMessage(`{"sessionUpdate":"replay_complete"}`)); err != nil {
		t.Fatal(err)
	}
	announce(t, s, "root", running)
	if !confirmed(s) {
		t.Fatal("current not taken")
	}
	done(true)
	if !confirmed(s) {
		t.Fatal("lost with the response")
	}
	// Without a replay the updates are current at once; a failure discards them.
	done = reopened(t, s, false)
	announce(t, s, "root", running)
	if !confirmed(s) {
		t.Fatal("resume")
	}
	done(false)
	if confirmed(s) {
		t.Fatal("kept after a failed resume")
	}
	// Another request waits for the answer to the one before; an answer counts once.
	first := reopened(t, s, true)
	short, stop := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer stop()
	if _, err := s.Reopen(short, "root", true); err == nil {
		t.Fatal("two at a time")
	}
	first(true)
	reopened(t, s, true)
	first(true)
	announce(t, s, "root", running)
	if confirmed(s) {
		t.Fatal("the older request ended the newer one's replay")
	}
}

func reopened(t *testing.T, s *Subagents, replay bool) func(bool) {
	t.Helper()
	done, err := s.Reopen(context.Background(), "root", replay)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

func TestParseState(t *testing.T) {
	s, err := ParseState([]byte(`{"state":"idle","stopReason":"end_turn","background":[{"type":"terminal","terminalId":"t1"},{"type":"subagent","sessionId":"a"}]}`))
	if err != nil || !s.BackgroundKnown || !reflect.DeepEqual(s.Background, []Work{{"terminal", "t1"}, {"subagent", "a"}}) {
		t.Fatalf("%+v %v", s, err)
	}
	if s, _ = ParseState([]byte(`{"state":"idle"}`)); s.BackgroundKnown {
		t.Fatal("an unreported list is known")
	}
}

// A child's own state_update is its state; a session that is no child has none here.
func TestSubagentOwnState(t *testing.T) {
	s := NewSubagents()
	announce(t, s, "root", `"sessionId":"a","state":{"state":"running"}`)
	idle := json.RawMessage(`{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn"}`)
	if n, ok, err := s.Apply("a", idle); err != nil || !ok || n.State.Activity != StateIdle {
		t.Fatalf("%+v %v %v", n, ok, err)
	}
	if _, ok, err := s.Apply("root", idle); ok || err != nil {
		t.Fatal("the root is a child")
	}
	// What was received before the connection ended may be handled after it.
	s.Disconnected()
	if n := announce(t, s, "root", `"sessionId":"a","capabilities":{"cancel":{}},"state":{"state":"running"}`); n.CanCancel || n.State.Activity != "" {
		t.Fatalf("revived: %+v", n)
	}
}
