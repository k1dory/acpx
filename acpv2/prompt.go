package acpv2

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	acp "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"

	"github.com/k1dory/acpx"
)

// Submission is one prompt a person submitted: the same on every attempt to send it. Its key
// lets the agent tell an attempt from a new prompt, on this connection and on later ones.
type Submission struct {
	SessionID v2.SessionId      `json:"session_id"`
	Key       v2.IdempotencyKey `json:"key"`
	Prompt    []v2.ContentBlock `json:"prompt"`
	Created   time.Time         `json:"created"`
	// Attempts is how many times it was sent, or was about to be.
	Attempts int `json:"attempts"`
}

// NewSubmission gives a prompt its key. Make one for each prompt submitted, also when its text
// repeats an earlier one's.
func NewSubmission(sessionID v2.SessionId, prompt ...v2.ContentBlock) Submission {
	return Submission{SessionID: sessionID, Key: v2.IdempotencyKey(uuid()), Prompt: prompt, Created: time.Now().UTC()}
}

// uuid is a random UUID (RFC 9562, version 4).
func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// PromptBlocks is acpx.PromptBlocks for ACP v2: the text and a link for each attached file.
func PromptBlocks(text string, files []string) ([]v2.ContentBlock, error) {
	blocks := []v2.ContentBlock{v2.TextBlock(text)}
	for _, f := range files {
		name, uri, err := acpx.FileLink(f)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, v2.ContentBlock{ResourceLink: &v2.ContentBlockResourceLink{Type: "resource_link", Name: name, Uri: uri}})
	}
	return blocks, nil
}

// Delivery is what is known of a submission that failed.
type Delivery string

const (
	// NotSent: nothing was written to the agent. It is safe to submit again.
	NotSent Delivery = "not_sent"
	// Rejected: the agent answered with an error: it did not take the prompt.
	Rejected Delivery = "rejected"
	// Unknown: the prompt was sent and no answer came. The agent may have it, and may have run it.
	Unknown Delivery = "unknown"
)

// SubmitError is a submission that failed. After Unknown, submit Submission again, on a new
// connection after Resume: the same key keeps the agent from taking the prompt twice, as long as
// it keeps the message. It need not keep one it runs by itself, such as a slash command, once the
// connection is lost: where a second run would do harm, ask the person first.
type SubmitError struct {
	Submission Submission
	Delivery   Delivery
	Err        error
}

func (e *SubmitError) Error() string {
	return fmt.Sprintf("acpv2: prompt %s (%s): %v", e.Submission.Key, e.Delivery, e.Err)
}

func (e *SubmitError) Unwrap() error { return e.Err }

// Turn is a prompt the agent took.
type Turn struct {
	c          *Conn
	sessionID  string
	messageID  string
	insertedAt uint64
	retry      bool
	sentAt     uint64 // where the session was when it was sent
	// undecided is closed when a prompt sent again showed no sign of being taken only this time;
	// nil when that is no question.
	undecided chan struct{}
	timer     *time.Timer
	done      chan struct{}
	result    Result
	err       error
}

// Result is how the work a prompt started, or joined, ended.
type Result struct {
	// State is the idle state that ended it: the stop reason, the error, the work that goes on in
	// the background.
	State acpx.State
	// Earlier: the agent had the prompt from an earlier attempt and its work was over before this
	// one. State is then the session's now, not necessarily that of the prompt's end.
	Earlier bool
}

// MessageID is the id of the user message the prompt became.
func (t *Turn) MessageID() v2.MessageId { return v2.MessageId(t.messageID) }

// Wait waits for the end of the foreground work the prompt is part of. An error is the
// connection's, the session's (ErrSessionClosed) or ctx's; work that failed is a Result whose
// State has the stop reason error. For a prompt sent again it may be ErrUndecided. The end of ctx does not stop the work: Conn.Cancel does.
func (t *Turn) Wait(ctx context.Context) (Result, error) {
	select {
	case <-t.done:
		return t.result, t.err
	default:
	}
	t.c.mu.Lock()
	undecided := t.undecided
	t.c.mu.Unlock()
	select {
	case <-t.done:
		return t.result, t.err
	case <-undecided:
		t.c.mu.Lock()
		still := t.undecided == undecided
		if still {
			t.undecided = nil // the next Wait waits on
		}
		t.c.mu.Unlock()
		if still {
			return Result{}, ErrUndecided
		}
		return t.Wait(ctx)
	case <-ctx.Done():
		return Result{}, context.Cause(ctx)
	case <-t.c.Done():
		// The end may have come just before the connection's.
		t.c.mu.Lock()
		defer t.c.mu.Unlock()
		select {
		case <-t.done:
			return t.result, t.err
		default:
			return Result{}, t.c.lost()
		}
	}
}

// writeGrace is how long a prompt's write may go on after the end of Submit's context.
const writeGrace = time.Second

// Submit sends a prompt and returns when the agent took it, which is before its work ends
// (Turn.Wait). It may be sent while the session works: the agent takes it at once or holds it,
// and Submit waits with it. An error is a *SubmitError.
//
// With an Outbox the submission is stored before it is sent, and removed once the agent took or
// rejected it. What is left there after a crash or a lost connection is to be submitted again
// after Resume, or removed: Conn never sends it on its own.
func (c *Conn) Submit(ctx context.Context, s Submission) (*Turn, error) {
	fail := func(d Delivery, err error) (*Turn, error) {
		return nil, &SubmitError{Submission: s, Delivery: d, Err: err}
	}
	if len(s.Key) == 0 || len(s.Key) > 255 {
		return fail(NotSent, errors.New("a key of 1 to 255 characters is needed (NewSubmission)"))
	}
	id := string(s.SessionID)
	if err := c.subagents.Permit(v2.AgentMethodSessionPrompt, id); err != nil {
		return fail(NotSent, err)
	}
	req, err := c.view.PreparePrompt(v2.PromptRequest{SessionId: s.SessionID, Prompt: s.Prompt, IdempotencyKey: &s.Key})
	if err != nil {
		return fail(NotSent, err)
	}
	defer req.Abandon()
	if ctx.Err() != nil {
		return fail(NotSent, context.Cause(ctx))
	}
	retry := s.Attempts > 0
	s.Attempts++
	if c.opts.Outbox != nil {
		if err := c.opts.Outbox.Save(s); err != nil {
			s.Attempts--
			return fail(NotSent, fmt.Errorf("outbox: %w", err))
		}
	}

	t := &Turn{c: c, sessionID: id, retry: retry, done: make(chan struct{})}
	c.mu.Lock()
	ses := c.sessionLocked(id)
	ses.turns = append(ses.turns, t)
	t.sentAt = ses.pos
	c.mu.Unlock()
	drop := func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		ses.finish(t, Result{}, ErrSessionClosed)
	}

	// The response is taken in its place among the updates: what came before it was handled, what
	// comes after it waits.
	_ = req.ObserveResponse(func(_ context.Context, r acp.RPCResponse) error {
		if m := messageID(r); m != "" {
			c.taken(ses, t, m)
		}
		return nil
	})
	// A write that began is let finish: only a request that was dispatched can be withdrawn.
	writeCtx, stopWrite := context.WithCancelCause(context.WithoutCancel(ctx))
	defer stopWrite(nil)
	defer context.AfterFunc(ctx, func() {
		time.AfterFunc(writeGrace, func() { stopWrite(context.Cause(ctx)) })
	})()
	if err := req.Dispatch(writeCtx, acp.DispatchOptions{}); err != nil {
		drop()
		if acp.RequestMayHaveBeenSubmitted(err) {
			return fail(Unknown, err)
		}
		return fail(NotSent, err)
	}
	if _, err := req.Wait(ctx); err != nil {
		drop()
		var re *acp.RequestError
		if errors.As(err, &re) && ctx.Err() == nil {
			c.outboxRemove(s)
			return fail(Rejected, re)
		}
		if ctx.Err() != nil {
			// The agent may still withdraw a prompt it holds.
			cancelCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer stop()
			_ = req.CancelRequest(cancelCtx)
		}
		return fail(Unknown, err)
	}
	c.mu.Lock()
	taken := t.messageID != ""
	c.mu.Unlock()
	if !taken {
		drop()
		return fail(Unknown, errors.New("the agent answered without the message's id"))
	}
	c.outboxRemove(s)
	return t, nil
}

func (c *Conn) outboxRemove(s Submission) {
	if c.opts.Outbox == nil {
		return
	}
	// Left behind, it is only sent again with its key.
	if err := c.opts.Outbox.Remove(s.SessionID, s.Key); err != nil {
		c.log("a delivered prompt stays in the outbox", err)
	}
}

// taken notes which message a prompt became and ends its turn when its work is over already.
func (c *Conn) taken(s *session, t *Turn, message string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t.messageID = message
	at, seen := s.inserted[message]
	if !seen {
		s.pos++
		at = s.pos
	}
	t.insertedAt = at
	s.settle(t)
	if t.retry && !seen && s.state.Activity == acpx.StateIdle {
		t.undecided = make(chan struct{})
		t.timer = time.AfterFunc(c.opts.RetrySettle, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if t.undecided != nil {
				close(t.undecided)
				t.timer = nil
			}
		})
	}
}

// decide: there is a sign that the agent took the prompt this time. Called with Conn.mu held.
func (t *Turn) decide() {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.undecided = nil
}
