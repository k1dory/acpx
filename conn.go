package acpx

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"

	acp "github.com/coder/acp-go-sdk"
)

// Conn is the client side of one ACP v1 connection: the SDK's connection (every method it has is
// Conn's) that also keeps the session's subagents and tool calls, and refuses to send for a
// subagent's session what the protocol does not allow. See package acpv2 for ACP v2.
type Conn struct {
	*acp.ClientSideConnection
	subagents *Subagents
	calls     *ToolCalls
	pipes     *replayMarker

	mu   sync.Mutex
	init acp.InitializeResponse
	// asked: permission requests as they were when they came, by their mark, until their answer
	// is sent (replayMarker).
	asked map[string]Request
}

// Dial connects client to an agent over its stdin and stdout. The client's methods are called
// after Conn took the update into account: in SessionUpdate and RequestPermission, Subagents and
// ToolCalls are already current. SessionUpdate is called for one update at a time; while it is
// behind, the agent's output is not read, so it must not wait for a request to the agent.
func Dial(client acp.Client, agentStdin io.Writer, agentStdout io.Reader) *Conn {
	c := &Conn{subagents: NewSubagents(), calls: NewToolCalls(1), asked: map[string]Request{}}
	ready := make(chan struct{})
	pipes := newReplayMarker(agentStdin, agentStdout)
	c.pipes = pipes
	pipes.answered = func(mark string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.asked, mark)
	}
	c.ClientSideConnection = acp.NewClientSideConnection(&observer{Client: client, conn: c, ready: ready}, pipes, pipes)
	close(ready)
	go func() {
		<-c.Done()
		c.subagents.Disconnected()
	}()
	return c
}

// ClientCapabilities is what a client built on acpx can take beyond the baseline: notices,
// compaction, subagents, plans by id and boolean options. The file system, terminals and
// elicitation are the client's own to declare.
func ClientCapabilities() acp.ClientCapabilities {
	return acp.ClientCapabilities{
		Plan:      &acp.PlanCapabilities{},
		Subagents: &acp.SubagentCapabilities{},
		Session: &acp.ClientSessionCapabilities{
			Notices:       &acp.NoticeCapabilities{},
			Compaction:    &acp.CompactionCapabilities{},
			ConfigOptions: &acp.SessionConfigOptionsCapabilities{Boolean: &acp.BooleanConfigOptionCapabilities{}},
		},
	}
}

// Subagents is the tree of the connection's child sessions.
func (c *Conn) Subagents() *Subagents { return c.subagents }

// ToolCalls is the connection's tool calls as they are now.
func (c *Conn) ToolCalls() *ToolCalls { return c.calls }

// Close ends the connection, and closes the agent's stdin and stdout when they are Closers. A
// SessionUpdate still running gets the end of its context a few seconds later, and Done follows.
// The end of the agent's output is seen without it, except by a client whose SessionUpdate does
// not return: call Close when the agent's process is gone. The process is the caller's to stop.
func (c *Conn) Close() error {
	c.pipes.close()
	return nil
}

// Agent is the agent's answer to initialize (zero before it).
func (c *Conn) Agent() acp.InitializeResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.init
}

// Initialize negotiates the connection and keeps the agent's answer.
func (c *Conn) Initialize(ctx context.Context, p acp.InitializeRequest) (acp.InitializeResponse, error) {
	r, err := c.ClientSideConnection.Initialize(ctx, p)
	if err != nil {
		return r, err
	}
	if r.ProtocolVersion != acp.ProtocolVersionNumber {
		return r, fmt.Errorf("acpx: the agent speaks ACP version %d, this connection version %d", r.ProtocolVersion, acp.ProtocolVersionNumber)
	}
	c.mu.Lock()
	c.init = r
	c.mu.Unlock()
	return r, nil
}

// TakesSystemPrompt reports whether the agent takes the client's instructions as a system prompt
// (SystemPrompt). An agent that does not ignores them: give them another way.
func (c *Conn) TakesSystemPrompt() bool {
	return c.Agent().AgentCapabilities.SessionCapabilities.SystemPrompt != nil
}

// SystemPrompt is a session request's system prompt: text added to the agent's own instructions.
// nil for no text.
func SystemPrompt(text string) *acp.SystemPrompt {
	if text == "" {
		return nil
	}
	return &acp.SystemPrompt{Mode: acp.SystemPromptModeAppend, Content: []acp.ContentBlock{acp.TextBlock(text)}}
}

// PermissionRequest describes a permission request with all that is known of its tool call: what
// the request says and what the call's updates said before it (its diff, its command). Call it
// in the client's RequestPermission: updates sent after the request do not change it there.
func (c *Conn) PermissionRequest(p acp.RequestPermissionRequest) Request {
	c.mu.Lock()
	r, ok := c.asked[permissionMark(p)]
	c.mu.Unlock()
	if ok {
		return r
	}
	return permissionRequest(c.calls, p)
}

// Prompt sends a prompt and returns when its turn ends.
func (c *Conn) Prompt(ctx context.Context, p acp.PromptRequest) (r acp.PromptResponse, err error) {
	if err := c.subagents.Permit(acp.AgentMethodSessionPrompt, string(p.SessionId)); err != nil {
		return r, err
	}
	return c.ClientSideConnection.Prompt(ctx, p)
}

// Cancel stops a session's work; a subagent's only when it takes that (Subagent.CanCancel).
func (c *Conn) Cancel(ctx context.Context, p acp.CancelNotification) error {
	if err := c.subagents.Permit(acp.AgentMethodSessionCancel, string(p.SessionId)); err != nil {
		return err
	}
	return c.ClientSideConnection.Cancel(ctx, p)
}

// LoadSession continues a session and replays its history. The end of ctx ends the wait, not the
// load; another load of the session waits for that one's answer first.
func (c *Conn) LoadSession(ctx context.Context, p acp.LoadSessionRequest) (r acp.LoadSessionResponse, err error) {
	if err := c.subagents.Permit(acp.AgentMethodSessionLoad, string(p.SessionId)); err != nil {
		return r, err
	}
	if ctx.Err() != nil {
		return r, context.Cause(ctx)
	}
	done, err := c.subagents.Reopen(ctx, string(p.SessionId), true)
	if err != nil {
		return r, err
	}
	c.calls.Forget(string(p.SessionId)) // the replay tells them again
	for _, child := range c.subagents.Descendants(string(p.SessionId)) {
		c.calls.Forget(child.SessionID)
	}
	// The request goes on when ctx ends: only the agent's answer tells that no more history comes.
	type answer struct {
		r   acp.LoadSessionResponse
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		r, err := c.ClientSideConnection.LoadSession(context.WithoutCancel(ctx), p)
		done(err == nil)
		answered <- answer{r, err}
	}()
	select {
	case a := <-answered:
		return a.r, a.err
	case <-ctx.Done():
		return r, context.Cause(ctx)
	}
}

// ResumeSession continues a session without its history.
func (c *Conn) ResumeSession(ctx context.Context, p acp.ResumeSessionRequest) (r acp.ResumeSessionResponse, err error) {
	if err := c.subagents.Permit(acp.AgentMethodSessionResume, string(p.SessionId)); err != nil {
		return r, err
	}
	done, err := c.subagents.Reopen(ctx, string(p.SessionId), false)
	if err != nil {
		return r, err
	}
	r, err = c.ClientSideConnection.ResumeSession(ctx, p)
	done(err == nil)
	return r, err
}

// CloseSession ends a session and its subagents on the agent's side.
func (c *Conn) CloseSession(ctx context.Context, p acp.CloseSessionRequest) (r acp.CloseSessionResponse, err error) {
	if err := c.subagents.Permit(acp.AgentMethodSessionClose, string(p.SessionId)); err != nil {
		return r, err
	}
	if r, err = c.ClientSideConnection.CloseSession(ctx, p); err == nil {
		c.calls.Forget(c.subagents.Forget(string(p.SessionId))...)
	}
	return r, err
}

// DeleteSession deletes a session from the agent's list.
func (c *Conn) DeleteSession(ctx context.Context, p acp.DeleteSessionRequest) (r acp.DeleteSessionResponse, err error) {
	if err := c.subagents.Permit(acp.AgentMethodSessionDelete, string(p.SessionId)); err != nil {
		return r, err
	}
	return c.ClientSideConnection.DeleteSession(ctx, p)
}

// SetSessionMode changes a session's mode.
func (c *Conn) SetSessionMode(ctx context.Context, p acp.SetSessionModeRequest) (r acp.SetSessionModeResponse, err error) {
	if err := c.subagents.Permit(acp.AgentMethodSessionSetMode, string(p.SessionId)); err != nil {
		return r, err
	}
	return c.ClientSideConnection.SetSessionMode(ctx, p)
}

// SetSessionConfigOption changes one of a session's options.
func (c *Conn) SetSessionConfigOption(ctx context.Context, p acp.SetSessionConfigOptionRequest) (r acp.SetSessionConfigOptionResponse, err error) {
	var id acp.SessionId
	switch {
	case p.ValueId != nil:
		id = p.ValueId.SessionId
	case p.Boolean != nil:
		id = p.Boolean.SessionId
	}
	if err := c.subagents.Permit(acp.AgentMethodSessionSetConfigOption, string(id)); err != nil {
		return r, err
	}
	return c.ClientSideConnection.SetSessionConfigOption(ctx, p)
}

// UnstableForkSession is the SDK's, refused for a subagent's session.
func (c *Conn) UnstableForkSession(ctx context.Context, p acp.UnstableForkSessionRequest) (r acp.UnstableForkSessionResponse, err error) {
	if err := c.subagents.Permit(acp.AgentMethodSessionFork, string(p.SessionId)); err != nil {
		return r, err
	}
	return c.ClientSideConnection.UnstableForkSession(ctx, p)
}

// UnstableSetSessionTitle is the SDK's, refused for a subagent's session.
func (c *Conn) UnstableSetSessionTitle(ctx context.Context, p acp.UnstableSetSessionTitleRequest) (r acp.UnstableSetSessionTitleResponse, err error) {
	if err := c.subagents.Permit(acp.AgentMethodSessionSetTitle, string(p.SessionId)); err != nil {
		return r, err
	}
	return c.ClientSideConnection.UnstableSetSessionTitle(ctx, p)
}

// UnstableArchiveSession is the SDK's, refused for a subagent's session.
func (c *Conn) UnstableArchiveSession(ctx context.Context, p acp.UnstableArchiveSessionRequest) (r acp.UnstableArchiveSessionResponse, err error) {
	if err := c.subagents.Permit(acp.AgentMethodSessionArchive, string(p.SessionId)); err != nil {
		return r, err
	}
	return c.ClientSideConnection.UnstableArchiveSession(ctx, p)
}

// UnstableUnarchiveSession is the SDK's, refused for a subagent's session.
func (c *Conn) UnstableUnarchiveSession(ctx context.Context, p acp.UnstableUnarchiveSessionRequest) (r acp.UnstableUnarchiveSessionResponse, err error) {
	if err := c.subagents.Permit(acp.AgentMethodSessionUnarchive, string(p.SessionId)); err != nil {
		return r, err
	}
	return c.ClientSideConnection.UnstableUnarchiveSession(ctx, p)
}

// observer is the client the SDK sees: the user's, with the connection's trackers in front.
type observer struct {
	acp.Client
	conn  *Conn
	ready <-chan struct{} // the Conn is whole
}

func (o *observer) SessionUpdate(ctx context.Context, n acp.SessionNotification) error {
	<-o.ready
	// An update the trackers refuse (a broken tree) is still the client's to see.
	var treeErr, callErr error
	switch u := n.Update; {
	case u.AgentMessageChunk != nil, u.AgentThoughtChunk != nil, u.UserMessageChunk != nil:
		// Most of what an agent sends, and nothing to the trackers.
	case u.ToolCall != nil, u.ToolCallUpdate != nil:
		_, _, callErr = o.conn.calls.Apply(string(n.SessionId), u)
	default:
		_, _, treeErr = o.conn.subagents.Apply(string(n.SessionId), u)
	}
	if err := o.Client.SessionUpdate(ctx, n); err != nil {
		return err
	}
	if treeErr != nil {
		return treeErr // the SDK logs it
	}
	return callErr
}

func (o *observer) RequestPermission(ctx context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	<-o.ready
	return o.Client.RequestPermission(ctx, p)
}

// The optional interfaces of a client: one it does not have answers as the SDK would.

func (o *observer) HandleExtensionMethod(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case replayedMethod:
		<-o.ready
		o.replayed(ctx, params)
		return nil, nil
	case seenMethod:
		<-o.ready
		o.conn.pipes.seen()
		return nil, nil
	case askedMethod:
		<-o.ready
		return nil, o.asked(params)
	}
	if h, ok := o.Client.(acp.ExtensionMethodHandler); ok {
		return h.HandleExtensionMethod(ctx, method, params)
	}
	return nil, acp.NewMethodNotFound(method)
}

func (o *observer) UnstableAuthStatusUpdate(ctx context.Context, p acp.UnstableAuthStatusUpdateNotification) error {
	if h, ok := o.Client.(acp.ClientUnstableAuthStatusUpdate); ok {
		return h.UnstableAuthStatusUpdate(ctx, p)
	}
	return acp.NewMethodNotFound(acp.ClientMethodAuthStatusUpdate)
}

func (o *observer) UnstableMessageMcp(ctx context.Context, p acp.UnstableMessageMcpRequest) (acp.UnstableMessageMcpResponse, error) {
	if h, ok := o.Client.(acp.ClientUnstableMessageMcp); ok {
		return h.UnstableMessageMcp(ctx, p)
	}
	return acp.UnstableMessageMcpResponse{}, acp.NewMethodNotFound(acp.ClientMethodMcpMessage)
}
