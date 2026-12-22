package acpx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

// Pending holds the requests waiting for a person, by id.
type Pending struct {
	mu     sync.Mutex
	reqs   map[string]*waiting
	closed bool
	done   chan struct{} // closed by Close: every wait ends
}

type waiting struct {
	req      Request
	ch       chan Reply // the reply, once (buffered)
	resolved bool
}

// NewPending is an empty set of requests.
func NewPending() *Pending { return &Pending{reqs: map[string]*waiting{}, done: make(chan struct{})} }

// Open gives r a fresh id and holds it until Wait returns. After Close, the request is opened
// but Wait returns at once: nobody will answer it.
func (p *Pending) Open(r Request) Request {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	r.ID = "req_" + hex.EncodeToString(b)
	p.mu.Lock()
	p.reqs[r.ID] = &waiting{req: r, ch: make(chan Reply, 1)}
	p.mu.Unlock()
	return r
}

// ErrNoRequest: the reply names no request waiting (answered already, timed out, never was).
var ErrNoRequest = errors.New("no such request waiting")

// Resolve hands a reply to the request it names. A request takes one reply: the first; it is
// held for Wait even when Wait has not started yet.
func (p *Pending) Resolve(reply Reply) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	w, ok := p.reqs[reply.RequestID]
	if !ok || w.resolved || p.closed {
		return ErrNoRequest
	}
	w.resolved = true
	w.ch <- reply
	return nil
}

// ResolveElicitation resolves the link question with this elicitation id as accepted (the agent
// reported it complete); id is the request's, ok false when none waits.
func (p *Pending) ResolveElicitation(elicitationID string) (id string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for rid, w := range p.reqs {
		if w.req.Kind == RequestURL && w.req.ElicitationID == elicitationID && elicitationID != "" && !w.resolved && !p.closed {
			w.resolved = true
			w.ch <- Reply{RequestID: rid, Action: ActionAccept}
			return rid, true
		}
	}
	return "", false
}

// Wait waits for the reply to an open request; ok is false when the context ended, timeout
// passed (0: no limit) or Pending was closed first. The request is closed either way. A reply
// that came before Wait started is returned.
func (p *Pending) Wait(ctx context.Context, id string, timeout time.Duration) (reply Reply, ok bool) {
	p.mu.Lock()
	w := p.reqs[id]
	p.mu.Unlock()
	if w == nil {
		return Reply{}, false
	}
	defer func() {
		p.mu.Lock()
		delete(p.reqs, id)
		p.mu.Unlock()
	}()
	var expire <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		expire = t.C
	}
	select {
	case reply = <-w.ch:
		return reply, true
	case <-ctx.Done():
	case <-expire:
	case <-p.done:
	}
	p.mu.Lock()
	resolved := w.resolved
	w.resolved = true // a late reply finds nothing
	p.mu.Unlock()
	if resolved && len(w.ch) > 0 {
		return <-w.ch, true // answered at the last moment: the answer stands
	}
	return Reply{}, false
}

// Close ends every wait without a reply and every one to come: nobody will answer any more
// (the conversation closed).
func (p *Pending) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.closed = true
		close(p.done)
	}
}

// Closed reports whether Close was called.
func (p *Pending) Closed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// Waiting lists the ids of the requests waiting.
func (p *Pending) Waiting() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]string, 0, len(p.reqs))
	for id := range p.reqs {
		ids = append(ids, id)
	}
	return ids
}
