package acpv2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	acp "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"

	"github.com/k1dory/acpx"
)

// session is what the connection keeps of one session: its state and the prompts whose work has
// not ended.
type session struct {
	state    acpx.State
	turns    []*Turn
	pos      uint64            // grows with each update that counts here
	inserted map[string]uint64 // message id → where its update came first, or its replay
	ends     []end             // where work ended; kept while a prompt waits
	idleAt   uint64            // where the last idle state came
	replay   *replay           // the history being replayed
	past     map[string]bool   // messages first seen in a history
	wasBusy  bool              // see replay.busy
}

// replay is a resume with history. What comes in it says which messages the session has, and
// nothing certain of what it is doing now.
type replay struct {
	complete bool
	// busy: a state of work came. It may be of the past, or have been on its way when the resume
	// was sent; the first idle after the replay then ends that work.
	busy bool
}

func (s *session) endReplay(r *replay) {
	if r != nil && s.replay == r {
		s.replay = nil
		s.wasBusy = r.busy
	}
}

type end struct {
	pos   uint64
	state acpx.State
}

func (c *Conn) sessionLocked(id string) *session {
	s := c.sessions[id]
	if s == nil {
		s = &session{inserted: map[string]uint64{}, past: map[string]bool{}}
		c.sessions[id] = s
	}
	return s
}

// track takes an update into the session's state.
func (c *Conn) track(id string, u v2.SessionUpdate) error {
	message := ""
	switch {
	case u.UserMessage != nil:
		message = string(u.UserMessage.MessageId)
	case u.UserMessageChunk != nil:
		message = string(u.UserMessageChunk.MessageId)
	case u.StateUpdate != nil, u.ReplayComplete != nil:
	default:
		return nil
	}
	var state acpx.State
	if u.StateUpdate != nil {
		var err error
		if state, err = acpx.ParseState(u.StateUpdate); err != nil {
			return err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessionLocked(id)
	s.pos++
	switch {
	case message != "":
		if _, seen := s.inserted[message]; !seen {
			s.inserted[message] = s.pos
			s.past[message] = s.replay != nil
		}
		if s.replay != nil {
			return nil
		}
		for _, t := range s.turns {
			if t.messageID == message {
				t.decide() // reported live: taken now
			}
		}
	case u.ReplayComplete != nil:
		if s.replay != nil {
			s.replay.complete = true
			s.endReplay(s.replay)
		}
	case s.replay != nil:
		s.replay.busy = s.replay.busy || state.Activity != acpx.StateIdle
	default:
		was := s.state.Activity
		busy := was != "" && was != acpx.StateIdle || s.wasBusy
		s.state, s.wasBusy = state, false
		if state.Activity == acpx.StateIdle {
			s.idleAt = s.pos
		} else {
			for _, t := range s.turns {
				if t.insertedAt != 0 {
					t.decide() // its work, or work it joined
				}
			}
		}
		// Only the change from work to idle ends it: a first or a repeated idle is a snapshot.
		if state.Activity == acpx.StateIdle && busy && len(s.turns) > 0 {
			s.ends = append(s.ends, end{s.pos, state})
		}
		for _, t := range slices.Clone(s.turns) {
			s.settle(t)
		}
		c.changedLocked()
	}
	return nil
}

func (c *Conn) changedLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// settle ends a turn when work ended after its message was inserted, or when the session had the
// message before the prompt was sent this time and is idle since.
func (s *session) settle(t *Turn) {
	if t.insertedAt == 0 {
		return
	}
	for _, e := range s.ends {
		if e.pos > t.insertedAt {
			s.finish(t, Result{State: e.state}, nil)
			return
		}
	}
	before := t.insertedAt <= t.sentAt || t.retry && s.past[t.messageID]
	if before && s.state.Activity == acpx.StateIdle && s.idleAt > t.insertedAt {
		s.finish(t, Result{State: s.state, Earlier: true}, nil)
	}
}

func (s *session) finish(t *Turn, r Result, err error) {
	s.turns = slices.DeleteFunc(s.turns, func(o *Turn) bool { return o == t })
	if len(s.turns) == 0 {
		s.ends = nil
	}
	select {
	case <-t.done:
	default:
		t.result, t.err = r, err
		close(t.done)
	}
}

// State is a session's work as last reported: the zero State before the agent said anything of a
// resumed session.
func (c *Conn) State(sessionID v2.SessionId) acpx.State {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.sessions[string(sessionID)]; s != nil {
		st := s.state
		st.Background = slices.Clone(st.Background)
		return st
	}
	return acpx.State{}
}

// WaitQuiet waits until nothing of a session runs: it is idle and has no background work. An agent
// that does not report that list is taken by its subagents: none is known to work. An agent may start work again right after it (a follow-up of
// background work that finished): give it a moment before freeing what it runs in.
func (c *Conn) WaitQuiet(ctx context.Context, sessionID v2.SessionId) error {
	for {
		c.mu.Lock()
		s, changed := c.sessions[string(sessionID)], c.changed
		var st acpx.State
		if s != nil {
			st = s.state
		}
		c.mu.Unlock()
		quiet := st.Activity == acpx.StateIdle && len(st.Background) == 0
		if quiet && !st.BackgroundKnown {
			quiet = !slices.ContainsFunc(c.subagents.Descendants(string(sessionID)), func(n acpx.Subagent) bool {
				return n.State.Activity == acpx.StateRunning || n.State.Activity == acpx.StateRequiresAction || len(n.State.Background) > 0
			})
		}
		if quiet {
			return nil
		}
		if s == nil {
			return ErrSessionClosed
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-c.Done():
			return c.lost()
		}
	}
}

// NewSession starts a session.
func (c *Conn) NewSession(ctx context.Context, p v2.NewSessionRequest) (v2.NewSessionResponse, error) {
	return acp.SendRequestWithResponseHook(c.raw, ctx, v2.AgentMethodSessionNew, p, func(_ context.Context, r v2.NewSessionResponse) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		// A new session is idle until the agent says otherwise, which it may have done already.
		if s := c.sessionLocked(string(r.SessionId)); s.state.Activity == "" {
			s.state.Activity = acpx.StateIdle
		}
		return nil
	})
}

// Resumed is a session resumed.
type Resumed struct {
	v2.ResumeSessionResponse
	// Replayed: the agent sent all the history it had to replay. False after an error means the
	// updates received are not the whole of it.
	Replayed bool
}

// Resume continues a session on this connection. With ReplayFrom set the agent replays its
// history first. It is safe to repeat. The end of ctx ends the wait, not the resume;
// another resume of the session waits for that one's answer first.
func (c *Conn) Resume(ctx context.Context, p v2.ResumeSessionRequest) (Resumed, error) {
	id := string(p.SessionId)
	if err := c.subagents.Permit(v2.AgentMethodSessionResume, id); err != nil {
		return Resumed{}, err
	}
	if ctx.Err() != nil {
		return Resumed{}, context.Cause(ctx)
	}
	done, err := c.subagents.Reopen(ctx, id, p.ReplayFrom != nil)
	if err != nil {
		return Resumed{}, err
	}
	if p.ReplayFrom != nil && p.ReplayFrom.Start != nil { // the whole history tells them again
		c.calls.Forget(id)
		for _, child := range c.subagents.Descendants(id) {
			c.calls.Forget(child.SessionID)
		}
	}
	c.mu.Lock()
	s := c.sessionLocked(id)
	var history *replay
	if p.ReplayFrom != nil {
		history = &replay{}
	}
	s.replay = history
	if len(s.turns) == 0 {
		s.state, s.idleAt = acpx.State{}, 0 // the agent sends the current one
	}
	c.mu.Unlock()
	// The request goes on when ctx ends: only the agent's answer, whichever it is, tells that no
	// more history comes.
	type answer struct {
		r   v2.ResumeSessionResponse
		err error
	}
	answered := make(chan answer, 1)
	var once sync.Once
	over := func(ok bool) {
		once.Do(func() {
			done(ok)
			c.mu.Lock()
			defer c.mu.Unlock()
			s.endReplay(history)
		})
	}
	go func() {
		r, err := c.resume(context.WithoutCancel(ctx), p, over)
		over(err == nil) // no answer came
		answered <- answer{r, err}
	}()
	var a answer
	select {
	case a = <-answered:
	case <-ctx.Done():
		a.err = context.Cause(ctx)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return Resumed{ResumeSessionResponse: a.r, Replayed: history != nil && (history.complete || a.err == nil)}, a.err
}

// resume sends the request and calls over with the answer in its place among the updates, a refusal
// too: what the agent sends after it is current, and may be what ends a turn.
func (c *Conn) resume(ctx context.Context, p v2.ResumeSessionRequest, over func(ok bool)) (r v2.ResumeSessionResponse, err error) {
	req, err := acp.PrepareRequest[v2.ResumeSessionResponse](c.raw, v2.AgentMethodSessionResume, p)
	if err != nil {
		return r, err
	}
	defer req.Abandon()
	_ = req.ObserveResponse(func(_ context.Context, a acp.RPCResponse) error {
		over(a.Error == nil)
		return nil
	})
	if err := req.Dispatch(ctx, acp.DispatchOptions{}); err != nil {
		return r, err
	}
	return req.Wait(ctx)
}

// ReplayAll is ResumeSessionRequest.ReplayFrom for the whole history.
func ReplayAll() *v2.ReplayFrom {
	return &v2.ReplayFrom{Start: &v2.ReplayFromStartInline{Type: "start"}}
}

// CloseSession ends a session and its subagents on the agent's side. A session the agent no
// longer has is closed.
func (c *Conn) CloseSession(ctx context.Context, sessionID v2.SessionId) error {
	id := string(sessionID)
	if err := c.subagents.Permit(v2.AgentMethodSessionClose, id); err != nil {
		return err
	}
	if _, err := c.view.CloseSession(ctx, v2.CloseSessionRequest{SessionId: sessionID}); err != nil && !notFound(err) {
		return err
	}
	c.forget(id)
	return nil
}

// DeleteSession deletes a session. One the agent no longer has is deleted.
func (c *Conn) DeleteSession(ctx context.Context, sessionID v2.SessionId) error {
	id := string(sessionID)
	if err := c.subagents.Permit(v2.AgentMethodSessionDelete, id); err != nil {
		return err
	}
	if _, err := c.view.DeleteSession(ctx, v2.DeleteSessionRequest{SessionId: sessionID}); err != nil && !notFound(err) {
		return err
	}
	c.forget(id)
	return nil
}

func (c *Conn) forget(id string) {
	gone := c.subagents.Forget(id)
	c.calls.Forget(gone...)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range gone {
		if s := c.sessions[id]; s != nil {
			for _, t := range slices.Clone(s.turns) {
				s.finish(t, Result{State: s.state}, ErrSessionClosed)
			}
			delete(c.sessions, id)
		}
	}
	c.changedLocked()
}

func notFound(err error) bool {
	var re *acp.RequestError
	return errors.As(err, &re) && re.Code == codeResourceNotFound
}

// Cancel stops a session's foreground work, and drops its prompts not inserted yet; the turns
// end when the agent reports it idle. A subagent is stopped only when it takes that
// (acpx.Subagent.CanCancel).
func (c *Conn) Cancel(ctx context.Context, sessionID v2.SessionId) error {
	if err := c.subagents.Permit(v2.AgentMethodSessionCancel, string(sessionID)); err != nil {
		return err
	}
	return c.view.Cancel(ctx, v2.CancelSessionNotification{SessionId: sessionID})
}

// CancelToolCall stops one tool call, of a session or a subagent, that takes it
// (acpx.ToolCall.CanCancel).
func (c *Conn) CancelToolCall(ctx context.Context, sessionID v2.SessionId, toolCallID v2.ToolCallId) error {
	if t, _ := c.calls.Get(string(sessionID), string(toolCallID)); !t.CanCancel {
		return fmt.Errorf("acpv2: tool call %s does not take a cancel", toolCallID)
	}
	_, err := c.view.CancelToolCall(ctx, v2.CancelToolCallRequest{SessionId: sessionID, ToolCallId: toolCallID})
	return err
}

// SetTitle renames a session and returns the title the agent stored. The agent must declare it
// (capabilities.session.title).
func (c *Conn) SetTitle(ctx context.Context, sessionID v2.SessionId, title string) (string, error) {
	if err := c.subagents.Permit(v2.AgentMethodSessionSetTitle, string(sessionID)); err != nil {
		return "", err
	}
	if s := c.agent.Capabilities.Session; s == nil || s.Title == nil {
		return "", errors.New("acpv2: the agent does not rename sessions")
	}
	r, err := c.view.SetSessionTitle(ctx, v2.SetSessionTitleRequest{SessionId: sessionID, Title: title})
	return r.Title, err
}

// Configure selects want for a setting in a session (see acpx.Configure): options are those the
// agent gave last, the result those after the change, to be given to the next Configure.
func (c *Conn) Configure(ctx context.Context, sessionID v2.SessionId, options []v2.SessionConfigOption, s acpx.Setting, want string) ([]v2.SessionConfigOption, error) {
	if want == "" {
		return options, nil
	}
	if err := c.subagents.Permit(v2.AgentMethodSessionSetConfigOption, string(sessionID)); err != nil {
		return options, err
	}
	parsed, err := acpx.ParseOptions(options)
	if err != nil {
		return options, err
	}
	opt := s.Find(parsed)
	if opt == nil {
		return options, fmt.Errorf("the agent offers no %s option: %q is left to its configuration", s.Name, want)
	}
	value, change, err := s.Choose(opt, want)
	if err != nil || !change {
		return options, err
	}
	req := v2.SetSessionConfigOptionRequest{Id: &v2.SetSessionConfigOptionId{
		SessionId: sessionID, ConfigId: v2.SessionConfigId(opt.ID), Type: "id", Value: v2.SessionConfigValueId(value)}}
	if opt.Boolean {
		req = v2.SetSessionConfigOptionRequest{Boolean: &v2.SetSessionConfigOptionBoolean{
			SessionId: sessionID, ConfigId: v2.SessionConfigId(opt.ID), Type: "boolean", Value: value == "true"}}
	}
	r, err := c.view.SetSessionConfigOption(ctx, req)
	if err != nil {
		return options, fmt.Errorf("acp session/set_config_option %s=%s: %w", opt.ID, value, err)
	}
	return r.ConfigOptions, nil
}

// SystemPrompt is a session request's system prompt: text added to the agent's own instructions,
// for an agent that takes one (capabilities.session.systemPrompt). nil for no text.
func SystemPrompt(text string) *v2.SystemPrompt {
	if text == "" {
		return nil
	}
	return &v2.SystemPrompt{Mode: "append", Content: []v2.ContentBlock{v2.TextBlock(text)}}
}
