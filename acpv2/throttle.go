package acpv2

import (
	"bufio"
	"io"

	acp "github.com/caelis-labs/acp-go-sdk"
)

// throttle is the agent's output, one message at a time, and none that the limits on the updates
// waiting have no room for yet. The SDK closes the connection for such a message; this way the
// agent waits for the client instead, as it would for any reader of its stdout.
//
// The SDK reads again only when it has taken in every whole message it read before, so what
// barrier has received is then exact.
type throttle struct {
	r     *bufio.Reader
	close func() error // of what it reads
	b     *barrier
	count uint64
	bytes int
	frame int // the longest message the SDK takes
	done  <-chan struct{}

	out     []byte // read, not yet returned
	err     error  // to return after it
	midLine bool   // out ended inside a message
}

// newThrottle takes the limits over: the SDK's own on bytes becomes one that is not reached.
func newThrottle(r io.Reader, b *barrier, o *acp.ConnectionOptions) *throttle {
	d := acp.DefaultConnectionOptions()
	or := func(v, def int) int {
		if v <= 0 {
			return def // below 0 the SDK refuses it
		}
		return v
	}
	t := &throttle{r: bufio.NewReaderSize(r, 64<<10), close: func() error { return nil }, b: b,
		count: uint64(or(o.MaxQueuedNotifications, d.MaxQueuedNotifications)),
		bytes: or(o.MaxNotificationBytes, d.MaxNotificationBytes), frame: or(o.MaxFrameSize, d.MaxFrameSize)}
	if c, ok := r.(io.Closer); ok {
		t.close = c.Close
	}
	if o.MaxNotificationBytes >= 0 {
		// Room for a message longer than the limit, which goes alone, and for the one before it,
		// which the SDK still counts for a moment after it was handled.
		o.MaxNotificationBytes = t.bytes + 2*t.frame
	}
	return t
}

func (t *throttle) Close() error { return t.close() }

func (t *throttle) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(t.out) == 0 {
		if t.err != nil {
			return 0, t.err
		}
		t.fill()
		if !t.wait(len(t.out)) {
			return 0, io.EOF
		}
		if len(t.out) == 0 {
			return 0, t.err
		}
	}
	n := copy(p, t.out)
	t.out = t.out[n:]
	return n, nil
}

// fill reads the next message; one longer than the SDK takes passes in parts, for it to refuse.
func (t *throttle) fill() {
	t.out = nil
	for {
		chunk, err := t.r.ReadSlice('\n')
		t.out = append(t.out, chunk...)
		more := err == bufio.ErrBufferFull
		if more && !t.midLine && len(t.out) <= t.frame {
			continue
		}
		if t.midLine = more; !more {
			t.err = err
		}
		return
	}
}

// wait waits until there is room for a message of n bytes: at the latest when nothing waits. It is
// false when the connection ended.
func (t *throttle) wait(n int) bool {
	for {
		t.b.mu.Lock()
		waiting, size, moved := t.b.received-t.b.handled, t.b.receivedBytes-t.b.handledBytes, t.b.moved
		t.b.mu.Unlock()
		if waiting == 0 || waiting < t.count && size+n <= t.bytes {
			return true
		}
		select {
		case <-moved:
		case <-t.done:
			return false
		}
	}
}
