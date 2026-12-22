package acpv2

import (
	"io"

	acp "github.com/caelis-labs/acp-go-sdk"
)

// The SDK's defaults for acp.ConnectionOptions.
const (
	defaultQueued = 1024
	defaultBytes  = 32 << 20
)

// minNotification is less than the shortest notification with its newline.
const minNotification = 32

// throttle is the agent's output, read no further while the client has many updates to handle.
// The SDK closes the connection when more wait than its limits allow; this way the agent waits
// for the client instead, as it would for any reader of its stdout.
//
// The SDK reads again only when it has taken in every whole message it read before, so
// barrier.received is then exact.
type throttle struct {
	r     io.Reader
	b     *barrier
	count uint64 // the most updates waiting when more is read
	bytes uint64
	chunk int // the most read at once: no more messages than the queue still has room for
	done  <-chan struct{}
}

func newThrottle(r io.Reader, b *barrier, o acp.ConnectionOptions) *throttle {
	queued, size := o.MaxQueuedNotifications, o.MaxNotificationBytes
	if queued <= 0 {
		queued = defaultQueued
	}
	if size <= 0 {
		size = defaultBytes
	}
	return &throttle{r: r, b: b, count: uint64(queued / 2), bytes: uint64(size / 2), chunk: max(1, queued/2*minNotification)}
}

func (t *throttle) Read(p []byte) (int, error) {
	for {
		t.b.mu.Lock()
		waiting, size, moved := t.b.received-t.b.handled, t.b.receivedBytes-t.b.handledBytes, t.b.moved
		t.b.mu.Unlock()
		if waiting == 0 || waiting <= t.count && size <= t.bytes {
			return t.r.Read(p[:min(len(p), t.chunk)])
		}
		select {
		case <-moved:
		case <-t.done:
			return 0, io.EOF
		}
	}
}
