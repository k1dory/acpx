// Package acpv2 is the client side of ACP version 2 (Preview): prompts that are safe to retry,
// the end of the work a prompt started, sessions resumed after a lost connection, subagents,
// and what an agent asks a person. It uses the same types as package acpx for what both versions
// have (requests and replies, subagents, tool calls, options), so an application keeps one logic
// for the two.
//
// The protocol's own types come from github.com/caelis-labs/acp-go-sdk/experimental/v2. ACP v2
// is not frozen and that package says its API may change with it; so may this one.
package acpv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	acp "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"

	"github.com/k1dory/acpx"
)

// ErrVersion1: the agent speaks ACP v1 only. Its process has seen a v2 initialize, in which a v1
// agent does not find the client's capabilities: start it again and connect with acpx.Dial.
var ErrVersion1 = errors.New("acpv2: the agent speaks ACP version 1 only")

// ErrSessionClosed: the session was closed while something waited for it.
var ErrSessionClosed = errors.New("acpv2: session closed")

// ErrUndecided: the agent has the prompt, which was sent before, and nothing tells whether its work
// was done then or is still to start. The session's history does: Resume with ReplayAll before the
// prompt is sent again. Turn.Wait may be called again to wait on.
var ErrUndecided = errors.New("acpv2: the agent has the prompt; whether its work is done is not known")

// codes of the protocol's errors.
const (
	codeVersion          = -32022
	codeResourceNotFound = -32002
)

// Handler is what the application does with what the agent sends. Any field may be nil.
type Handler struct {
	// Update is called for each session update, one at a time, in order, after the connection
	// took it into account. It must not wait for a request to the agent: the answer may be behind
	// further updates, and while Update is far behind the agent's output is not read. Nor is its
	// end seen then: Close the connection when the agent's process is gone.
	Update func(ctx context.Context, n v2.UpdateSessionNotification)
	// Ask puts a permission or a question to a person and returns the reply; ctx ends when the
	// agent withdraws it. An error, or no Ask, answers that nobody chose. It runs beside Update,
	// after every update the agent sent before the request.
	Ask func(ctx context.Context, r acpx.Request) (acpx.Reply, error)
	// ElicitationComplete says that a link question (acpx.Request.ElicitationID) was completed.
	ElicitationComplete func(ctx context.Context, elicitationID string)
	// AuthStatus is called when the agent reports who is signed in.
	AuthStatus func(ctx context.Context, n v2.AuthStatusUpdateNotification)
}

// Options are a connection's settings.
type Options struct {
	Info v2.Implementation // the client's name and version; required
	// Capabilities is what the client declares. With Handler.Ask set and no Elicitation here,
	// forms and links are declared.
	Capabilities v2.ClientCapabilities
	Handler      Handler
	// Outbox keeps prompts until the agent has them, so that they survive the client's restart.
	// nil: they are kept only by the caller (SubmitError.Submission).
	Outbox Outbox
	// RetrySettle is how long Turn.Wait waits, for a prompt sent again to a session that is idle,
	// for a sign that the agent started work on it, before it returns ErrUndecided. 0: 2 s.
	RetrySettle time.Duration
	// Limits are the connection's bounds and logger; zero values are the SDK's defaults.
	Limits acp.ConnectionOptions
}

// Conn is the client side of one ACP v2 connection.
type Conn struct {
	raw       *acp.Connection
	view      *v2.ClientSideConnection
	opts      Options
	order     barrier
	subagents *acpx.Subagents
	calls     *acpx.ToolCalls
	agent     v2.InitializeResponse

	mu       sync.Mutex
	sessions map[string]*session
	changed  chan struct{} // closed, and made anew, at each change of a session's state
}

// Connect initializes an agent over its stdin and stdout. On an error the pipes are done with:
// stop the agent.
func Connect(ctx context.Context, agentStdin io.Writer, agentStdout io.Reader, opts Options) (*Conn, error) {
	if opts.RetrySettle == 0 {
		opts.RetrySettle = 2 * time.Second
	}
	if opts.Handler.Ask != nil && opts.Capabilities.Elicitation == nil {
		opts.Capabilities.Elicitation = &v2.ElicitationCapabilities{Form: &v2.ElicitationFormCapabilities{}, Url: &v2.ElicitationUrlCapabilities{}}
	}
	c := &Conn{opts: opts, subagents: acpx.NewSubagents(), calls: acpx.NewToolCalls(2),
		sessions: map[string]*session{}, changed: make(chan struct{})}
	c.order.calls, c.order.moved = c.calls, make(chan struct{})
	limits := opts.Limits
	limits.RejectBatch = true
	out := newThrottle(agentStdout, &c.order, &limits)
	raw, err := acp.NewUnstartedConnection(c.handle, agentStdin, out, limits)
	if err != nil {
		return nil, err
	}
	c.raw, out.done = raw, raw.Done()
	c.view = v2.NewClientSideConnectionView(raw, client{c})
	raw.SetInboundAdmission(c.order.admit)
	raw.Start()
	r, err := c.view.Negotiate(ctx, v2.InitializeRequest{ProtocolVersion: v2.ProtocolVersionNumber, Info: opts.Info, Capabilities: opts.Capabilities}, nil)
	if err == nil && r.V2 == nil {
		err = ErrVersion1
	}
	if err != nil {
		_ = raw.Close()
		return nil, versionError(err)
	}
	c.agent = *r.V2
	go func() {
		<-raw.Done()
		c.subagents.Disconnected()
	}()
	return c, nil
}

// versionError tells an agent's refusal of version 2 that names version 1.
func versionError(err error) error {
	var re *acp.RequestError
	if !errors.As(err, &re) || re.Code != codeVersion {
		return err
	}
	var data struct {
		Supported []int `json:"supported"`
	}
	if b, mErr := json.Marshal(re.Data); mErr == nil && json.Unmarshal(b, &data) == nil && slices.Contains(data.Supported, 1) {
		return fmt.Errorf("%w: %w", ErrVersion1, err)
	}
	return err
}

// Agent is the agent's answer to initialize.
func (c *Conn) Agent() v2.InitializeResponse { return c.agent }

// Raw is the SDK's connection, for what Conn has no method for. It does not check that a request
// is one a client may send for a subagent.
func (c *Conn) Raw() *v2.ClientSideConnection { return c.view }

// Subagents is the tree of the connection's child sessions.
func (c *Conn) Subagents() *acpx.Subagents { return c.subagents }

// ToolCalls is the connection's tool calls as they are now.
func (c *Conn) ToolCalls() *acpx.ToolCalls { return c.calls }

// Done is closed when the connection ended; Err says why.
func (c *Conn) Done() <-chan struct{} { return c.raw.Done() }

// Err is why the connection ended, nil before it did.
func (c *Conn) Err() error { return c.raw.Err() }

// Close ends the connection. The agent's process is the caller's to stop.
func (c *Conn) Close() error { return c.raw.Close() }

func (c *Conn) lost() error {
	if err := c.raw.Err(); err != nil {
		return err
	}
	return acp.ErrConnectionClosed
}

// barrier keeps the agent's permission requests in their place among its updates. The SDK runs
// requests beside the updates, a limited number at a time; a permission request may name a tool
// call whose diff is in the update just before, and is to show it as it is then, not after a
// later update. So a request waits for the updates before it, and an update first reads the
// permission requests before it that nobody has read yet. It never waits for one: its handler may
// not start until a person answers another.
type barrier struct {
	calls    *acpx.ToolCalls
	mu       sync.Mutex
	received uint64
	handled  uint64
	// The same in bytes, as the SDK counts them.
	receivedBytes, handledBytes int
	unread                      []*place      // permission requests, in the order of the wire
	moved                       chan struct{} // closed, and made anew, when handled grows
}

// place is where a message came: after `after` notifications (itself one of them, for one).
type place struct {
	after  uint64
	bytes  int
	params json.RawMessage // a permission request's, until it is read
	asked  acpx.Request
	err    error
}

type placeKey struct{}

// admit runs on the reader, in the order of the wire.
func (b *barrier) admit(ctx context.Context, method string, params json.RawMessage, kind acp.InboundKind) (context.Context, *acp.RequestError) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if kind == acp.InboundNotification {
		b.received++
		b.receivedBytes += len(method) + len(params)
	}
	p := &place{after: b.received, bytes: b.receivedBytes}
	if kind != acp.InboundNotification && method == v2.ClientMethodSessionRequestPermission {
		p.params = bytes.Clone(params)
		b.unread = append(b.unread, p)
	}
	return context.WithValue(ctx, placeKey{}, p), nil
}

// readLocked reads the permission requests that came before the notification n.
func (b *barrier) readLocked(n uint64) {
	for len(b.unread) > 0 && b.unread[0].after < n {
		p := b.unread[0]
		b.unread = b.unread[1:]
		p.asked, p.err = acpx.ParsePermission(b.calls, p.params)
		p.params = nil
	}
}

// begin is called before a notification is handled, done after it.
func (b *barrier) begin(p *place) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.readLocked(p.after)
}

func (b *barrier) done(p *place) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handled, b.handledBytes = max(b.handled, p.after), max(b.handledBytes, p.bytes)
	close(b.moved)
	b.moved = make(chan struct{})
}

// wait waits for the notifications before a request, and reads the permission requests up to it.
func (b *barrier) wait(ctx context.Context, p *place) error {
	for {
		b.mu.Lock()
		ok, moved := b.handled >= p.after, b.moved
		if ok {
			b.readLocked(p.after + 1)
		}
		b.mu.Unlock()
		if ok {
			return nil
		}
		select {
		case <-moved:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

func (c *Conn) handle(ctx context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
	p, _ := ctx.Value(placeKey{}).(*place)
	if p == nil {
		return c.view.Handle(ctx, method, params)
	}
	switch method {
	case v2.ClientMethodSessionRequestPermission, v2.ClientMethodElicitationCreate:
		if err := c.order.wait(ctx, p); err != nil {
			return nil, acp.NewRequestCancelled(nil)
		}
	default:
		if info, ok := acp.InboundInfoFromContext(ctx); !ok || info.Kind == acp.InboundNotification {
			c.order.begin(p)
			defer c.order.done(p)
		}
	}
	return c.view.Handle(ctx, method, params)
}

// client is what the SDK calls.
type client struct{ c *Conn }

func (h client) SessionUpdate(ctx context.Context, n v2.UpdateSessionNotification) error {
	c, id := h.c, string(n.SessionId)
	var child bool
	var treeErr, callErr error
	switch u := n.Update; {
	case u.AgentMessageChunk != nil, u.AgentThoughtChunk != nil, u.UserMessageChunk != nil, u.TerminalOutputChunk != nil:
		// Most of what an agent sends, and nothing to the trackers.
	case u.ToolCallUpdate != nil, u.ToolCallContentChunk != nil:
		_, _, callErr = c.calls.Apply(id, u)
	default:
		_, child, treeErr = c.subagents.Apply(id, u)
	}
	stateErr := c.track(id, n.Update)
	if child {
		c.mu.Lock()
		c.changedLocked()
		c.mu.Unlock()
	}
	if c.opts.Handler.Update != nil {
		c.opts.Handler.Update(ctx, n)
	}
	return errors.Join(treeErr, callErr, stateErr) // the SDK logs it
}

func (h client) RequestPermission(ctx context.Context, _ v2.RequestPermissionRequest) (v2.RequestPermissionResponse, error) {
	at, ok := ctx.Value(placeKey{}).(*place)
	if !ok {
		return v2.RequestPermissionResponse{}, acp.NewInternalError(nil)
	}
	r, err := at.asked, at.err // read in its place
	if err != nil {
		return v2.RequestPermissionResponse{}, acp.NewInvalidParams(map[string]any{"error": err.Error()})
	}
	id := ""
	if reply, ok := h.c.ask(ctx, r); ok {
		if id, _, err = r.Permission(reply); err != nil {
			h.c.log("a reply that does not fit the permission request", err)
		}
	}
	if id == "" {
		return v2.RequestPermissionResponse{Outcome: v2.RequestPermissionOutcome{Cancelled: &v2.RequestPermissionOutcomeCancelled{Outcome: "cancelled"}}}, nil
	}
	return v2.RequestPermissionResponse{Outcome: v2.RequestPermissionOutcome{Selected: &v2.RequestPermissionOutcomeSelected{
		Outcome: "selected", OptionId: v2.PermissionOptionId(id)}}}, nil
}

func (h client) CreateElicitation(ctx context.Context, p v2.CreateElicitationRequest) (v2.CreateElicitationResponse, error) {
	cancel := v2.CreateElicitationResponse{Cancel: &v2.CreateElicitationCancel{Action: acpx.ActionCancel}}
	r, err := acpx.ParseElicitation(p)
	if err != nil {
		return v2.CreateElicitationResponse{}, acp.NewInvalidParams(map[string]any{"error": err.Error()})
	}
	reply, ok := h.c.ask(ctx, r)
	if !ok {
		return cancel, nil
	}
	action, content, err := r.Elicitation(reply)
	if err != nil {
		h.c.log("a reply that does not fit the question", err)
	}
	switch action {
	case acpx.ActionAccept:
		accept := &v2.CreateElicitationAccept{Action: action}
		if content != nil {
			b, err := json.Marshal(content)
			if err == nil {
				err = json.Unmarshal(b, &accept.Content)
			}
			if err != nil {
				h.c.log("a form's content", err)
				return cancel, nil
			}
		}
		return v2.CreateElicitationResponse{Accept: accept}, nil
	case acpx.ActionDecline:
		return v2.CreateElicitationResponse{Decline: &v2.CreateElicitationDecline{Action: action}}, nil
	}
	return cancel, nil
}

func (h client) CompleteElicitation(ctx context.Context, n v2.CompleteElicitationNotification) error {
	if f := h.c.opts.Handler.ElicitationComplete; f != nil {
		f(ctx, string(n.ElicitationId))
	}
	return nil
}

func (h client) AuthStatusUpdate(ctx context.Context, n v2.AuthStatusUpdateNotification) error {
	if f := h.c.opts.Handler.AuthStatus; f != nil {
		f(ctx, n)
	}
	return nil
}

func (c *Conn) ask(ctx context.Context, r acpx.Request) (acpx.Reply, bool) {
	if c.opts.Handler.Ask == nil {
		return acpx.Reply{}, false
	}
	reply, err := c.opts.Handler.Ask(ctx, r)
	if err != nil {
		c.log("nobody answered the agent's request", err)
		return acpx.Reply{}, false
	}
	return reply, true
}

func (c *Conn) log(what string, err error) {
	if l := c.opts.Limits.Logger; l != nil {
		l.Warn("acpv2: "+what, "err", err)
	}
}
