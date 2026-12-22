package acpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
)

// What a session's foreground work is doing. An agent may report a state of its own too; it is
// kept as it came and means none of these.
const (
	StateRunning        = "running"
	StateIdle           = "idle"
	StateRequiresAction = "requires_action"
	StateUnknown        = "unknown"
)

// State is a session's work as the agent last reported it. The zero State is no report: neither
// running nor idle.
type State struct {
	Activity   string      `json:"state,omitempty"`
	StopReason string      `json:"stop_reason,omitempty"` // idle: end_turn, cancelled, error…
	Error      *StateError `json:"error,omitempty"`       // idle with the stop reason error
	// Background is the work that goes on apart from the foreground (ACP v2). It is known only
	// when BackgroundKnown: an agent that does not report the list says nothing about it.
	Background      []Work `json:"background,omitempty"`
	BackgroundKnown bool   `json:"background_known,omitempty"`
}

// StateError is why work ended.
type StateError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *StateError) Error() string { return fmt.Sprintf("%s (%d)", e.Message, e.Code) }

// Work is one item of background work: a terminal, tool_call or subagent, by its id.
type Work struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// ParseState reads a state (an SDK StateUpdate of either version, or its JSON).
func ParseState(v any) (State, error) {
	b, err := wireJSON(v)
	if err != nil {
		return State{}, err
	}
	var w struct {
		State      string      `json:"state"`
		StopReason string      `json:"stopReason"`
		Error      *StateError `json:"error"`
		Background *[]struct {
			Type       string `json:"type"`
			TerminalID string `json:"terminalId"`
			ToolCallID string `json:"toolCallId"`
			SessionID  string `json:"sessionId"`
		} `json:"background"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return State{}, fmt.Errorf("acpx: state: %w", err)
	}
	s := State{Activity: w.State, StopReason: w.StopReason, Error: w.Error}
	if w.Background != nil {
		s.BackgroundKnown = true
		for _, i := range *w.Background {
			s.Background = append(s.Background, Work{Type: i.Type, ID: i.TerminalID + i.ToolCallID + i.SessionID})
		}
	}
	return s, nil
}

// Subagent is a child session: one the agent made to delegate work to, with its own updates and
// requests under its own session id.
type Subagent struct {
	SessionID   string `json:"session_id"`
	ParentID    string `json:"parent_id"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	// Cwd and AdditionalDirectories are where the child works; empty / nil: where its parent does
	// (Subagents.Directories resolves that).
	Cwd                   string   `json:"cwd,omitempty"`
	AdditionalDirectories []string `json:"additional_directories,omitempty"`
	// CanCancel: the child takes session/cancel now. It takes no other request.
	CanCancel bool  `json:"can_cancel,omitempty"`
	State     State `json:"state"`
}

// ErrChildSession: the request is not one a client may send for a child session.
var ErrChildSession = errors.New("acpx: not permitted for a subagent's session")

// Subagents is the tree of child sessions of one connection, kept from the agent's updates. It
// is safe for concurrent use.
type Subagents struct {
	mu      sync.Mutex
	nodes   map[string]*Subagent
	order   []string
	reopens map[string]*reopen // by the session being loaded or resumed
	ended   bool               // the connection did: nothing is confirmed any more
}

// reopen is a session/load or session/resume in progress.
type reopen struct {
	replay bool
	live   map[string]bool // sessions whose replay is over (replay_complete)
	over   chan struct{}   // closed when the agent answered
}

// NewSubagents is an empty tree.
func NewSubagents() *Subagents {
	return &Subagents{nodes: map[string]*Subagent{}, reopens: map[string]*reopen{}}
}

// Apply takes one session update (an SDK SessionUpdate of either version, or its JSON); sessionID
// is the session the update was sent for. For a subagent_update, and a state_update of a child's
// own, the result is the child it is about, after it. ok is false for every other update.
//
// An update that would break the tree (a child of itself, a second parent, a cycle) changes
// nothing and is an error.
func (s *Subagents) Apply(sessionID string, update any) (child Subagent, ok bool, err error) {
	b, err := wireJSON(update)
	if err != nil {
		return Subagent{}, false, err
	}
	switch updateKind(b) {
	case "replay_complete":
		s.mu.Lock()
		defer s.mu.Unlock()
		if r := s.reopens[s.rootLocked(sessionID)]; r != nil {
			r.live[sessionID] = true
		}
		return Subagent{}, false, nil
	case "state_update":
		state, err := ParseState(b)
		if err != nil {
			return Subagent{}, false, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		n := s.nodes[sessionID]
		if n == nil {
			return Subagent{}, false, nil
		}
		if s.currentLocked(sessionID) {
			n.State = state
		}
		return n.clone(), true, nil
	case "subagent_update":
	default:
		return Subagent{}, false, nil
	}
	var w struct {
		SessionID    string          `json:"sessionId"`
		Title        patch[string]   `json:"title"`
		Description  patch[string]   `json:"description"`
		Cwd          patch[string]   `json:"cwd"`
		Directories  patch[[]string] `json:"additionalDirectories"`
		Capabilities patch[struct {
			Cancel *struct{} `json:"cancel"`
		}] `json:"capabilities"`
		State patch[json.RawMessage] `json:"state"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return Subagent{}, false, fmt.Errorf("acpx: subagent_update: %w", err)
	}
	var state State
	if w.State.set && !w.State.null {
		if state, err = ParseState(w.State.value); err != nil {
			return Subagent{}, false, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.nodes[w.SessionID]
	switch {
	case w.SessionID == "":
		return Subagent{}, false, errors.New("acpx: subagent_update without a child session id")
	case n != nil && n.ParentID != sessionID:
		return Subagent{}, false, fmt.Errorf("acpx: subagent %s belongs to %s, not to %s", w.SessionID, n.ParentID, sessionID)
	case n == nil && slices.Contains(s.lineageLocked(sessionID), w.SessionID):
		return Subagent{}, false, fmt.Errorf("acpx: subagent %s would be its own ancestor", w.SessionID)
	case n == nil:
		n = &Subagent{SessionID: w.SessionID, ParentID: sessionID}
		s.nodes[w.SessionID] = n
		s.order = append(s.order, w.SessionID)
	}
	w.Title.apply(&n.Title, true)
	w.Description.apply(&n.Description, true)
	w.Cwd.apply(&n.Cwd, true)
	w.Directories.apply(&n.AdditionalDirectories, true)
	// What a replay says of a child's state and capabilities is history: it neither shows the
	// child working nor lets the client cancel it.
	if s.currentLocked(sessionID) {
		if w.Capabilities.set {
			n.CanCancel = w.Capabilities.value.Cancel != nil
		}
		if w.State.set {
			n.State = state
		}
	}
	return n.clone(), true, nil
}

// currentLocked: what an update sent for the session says holds now. It does not in a replay, nor
// once the connection ended (updates received before that may still be handled after it).
func (s *Subagents) currentLocked(sessionID string) bool {
	r := s.reopens[s.rootLocked(sessionID)]
	return !s.ended && (r == nil || !r.replay || r.live[sessionID])
}

// Reopen is to be called before session/load or session/resume is sent for a session: what was
// known of its children's state and capabilities no longer holds. replay: the agent replays the
// history (session/load, or session/resume with replayFrom); until the replay ends the updates
// do not say what is current. done is to be called with the agent's answer, also when the client
// no longer waits for it: until then history may come. One request at a time is open for a
// session: Reopen waits for the answer to the one before, or for the end of ctx.
func (s *Subagents) Reopen(ctx context.Context, sessionID string, replay bool) (done func(ok bool), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.reopens[sessionID] != nil {
		over := s.reopens[sessionID].over
		s.mu.Unlock()
		select {
		case <-over:
		case <-ctx.Done():
		}
		s.mu.Lock()
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
	}
	s.discardLocked(sessionID)
	r := &reopen{replay: replay, live: map[string]bool{}, over: make(chan struct{})}
	s.reopens[sessionID] = r
	return func(ok bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.reopens[sessionID] != r {
			return // called before
		}
		delete(s.reopens, sessionID)
		close(r.over)
		if !ok {
			s.discardLocked(sessionID)
		}
	}, nil
}

// endReplay: the updates from here on are current (session/load answered).
func (s *Subagents) endReplay(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.reopens[sessionID]; r != nil {
		r.replay = false
	}
}

func (s *Subagents) discardLocked(sessionID string) {
	for _, id := range s.descendantsLocked(sessionID) {
		s.nodes[id].State, s.nodes[id].CanCancel = State{}, false
	}
}

// Disconnected is to be called when the connection ended: no child's activity or capability is
// confirmed any more, nor by updates applied after it. The tree stays.
func (s *Subagents) Disconnected() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
	for _, n := range s.nodes {
		n.State, n.CanCancel = State{}, false
	}
}

// Permit is nil when the client may send method for the session: any for a session of its own;
// for a child only session/cancel, while the child takes it. tool_call/cancel and
// terminal/cancel depend on the call or terminal, not on the child, and pass.
func (s *Subagents) Permit(method, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.nodes[sessionID]
	switch {
	case n == nil, method == "session/cancel" && n.CanCancel, method == "tool_call/cancel", method == "terminal/cancel":
		return nil
	}
	return fmt.Errorf("%w: %s for %s", ErrChildSession, method, sessionID)
}

// Get is a child session as it is now; ok is false for a session that is not a known child.
func (s *Subagents) Get(sessionID string) (Subagent, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.nodes[sessionID]; n != nil {
		return n.clone(), true
	}
	return Subagent{}, false
}

// Children lists a session's own children, in the order they were announced.
func (s *Subagents) Children(sessionID string) []Subagent {
	return s.list(func(n *Subagent) bool { return n.ParentID == sessionID })
}

// Descendants lists the children of a session, their children, and so on, a parent before its
// children.
func (s *Subagents) Descendants(sessionID string) []Subagent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Subagent
	for _, id := range s.descendantsLocked(sessionID) {
		out = append(out, s.nodes[id].clone())
	}
	return out
}

func (s *Subagents) list(keep func(*Subagent) bool) []Subagent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Subagent
	for _, id := range s.order {
		if n := s.nodes[id]; keep(n) {
			out = append(out, n.clone())
		}
	}
	return out
}

// Root is the session of the client's own that a session descends from: itself when it is no child.
func (s *Subagents) Root(sessionID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rootLocked(sessionID)
}

// Directories is where a session works: its own directories, or what it inherits, each of the
// two on its own. cwd and additional are those the client gave the root session.
func (s *Subagents) Directories(sessionID, cwd string, additional []string) (string, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lineage := s.lineageLocked(sessionID)
	for _, id := range slices.Backward(lineage) {
		if n := s.nodes[id]; n != nil {
			if n.Cwd != "" {
				cwd = n.Cwd
			}
			if n.AdditionalDirectories != nil {
				additional = n.AdditionalDirectories
			}
		}
	}
	return cwd, slices.Clone(additional)
}

// Forget drops a session's descendants, and the session when it is a child; it returns the ids of
// all it dropped and the session's own.
func (s *Subagents) Forget(sessionID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	gone := append([]string{sessionID}, s.descendantsLocked(sessionID)...)
	for _, id := range gone {
		delete(s.nodes, id)
	}
	s.order = slices.DeleteFunc(s.order, func(id string) bool { return s.nodes[id] == nil })
	return gone
}

// lineageLocked is a session and its ancestors, up to the root. The tree has no cycle (Apply).
func (s *Subagents) lineageLocked(id string) []string {
	out := []string{id}
	for n := s.nodes[id]; n != nil; n = s.nodes[id] {
		id = n.ParentID
		out = append(out, id)
	}
	return out
}

func (s *Subagents) rootLocked(id string) string {
	l := s.lineageLocked(id)
	return l[len(l)-1]
}

func (s *Subagents) descendantsLocked(id string) []string {
	var out []string
	queue := []string{id}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, c := range s.order {
			if s.nodes[c].ParentID == parent {
				out, queue = append(out, c), append(queue, c)
			}
		}
	}
	return out
}

func (n *Subagent) clone() Subagent {
	out := *n
	out.AdditionalDirectories = slices.Clone(n.AdditionalDirectories)
	out.State.Background = slices.Clone(n.State.Background)
	return out
}
