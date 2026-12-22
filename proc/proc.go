// Package proc runs an ACP agent as a child process: its stdin and stdout for the connection, a
// stop that lets it finish first, and nothing of it left behind.
package proc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/k1dory/acpx/agents"
)

// Options are how an agent is run.
type Options struct {
	Dir string // the working directory; empty: the client's
	// Env is the agent's whole environment (KEY=value); nil: the client's. What the launch itself
	// needs is added to it, where Env does not set it.
	Env []string
	// Stderr takes the agent's log as it comes, beside Process.Log. Writes to it hold the agent up.
	Stderr io.Writer
	// Grace is how long the agent has to exit once its stdin closed, and again once it got
	// SIGTERM, before it is killed. 0: 5 s.
	Grace time.Duration
}

// Process is a running agent.
type Process struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser

	cmd    *exec.Cmd
	group  group
	grace  time.Duration
	exited chan struct{}
	err    error
	log    *tail
	stop   sync.Once
	gone   chan struct{}
}

// Start runs an agent. It is a process group of its own (a job on Windows), so that what it
// starts ends with it. ctx is not kept: Stop ends the agent.
func Start(l agents.Launch, o Options) (*Process, error) {
	if len(l.Args) == 0 {
		return nil, errors.New("proc: nothing to run")
	}
	cmd := exec.Command(l.Args[0], l.Args[1:]...)
	cmd.Dir = o.Dir
	env := o.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = append(append([]string{}, l.Environ()...), env...) // the last of a name counts
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// The pipe is not exec's: Wait would close it with output still in it.
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(err, stdin.Close())
	}
	log := &tail{next: o.Stderr}
	cmd.Stdout, cmd.Stderr = outW, log
	if o.Grace <= 0 {
		o.Grace = 5 * time.Second
	}
	// Stderr is copied by exec; a process that left the group with it open does not hold Wait up.
	cmd.WaitDelay = o.Grace
	p := &Process{Stdin: stdin, Stdout: outR, cmd: cmd, log: log, grace: o.Grace, exited: make(chan struct{}), gone: make(chan struct{})}
	if err := p.group.start(cmd); err != nil {
		return nil, errors.Join(fmt.Errorf("proc: %s: %w", l.Args[0], err), stdin.Close(), outR.Close(), outW.Close())
	}
	_ = outW.Close() // the agent has its copy
	go func() {
		p.err = cmd.Wait()
		close(p.exited)
	}()
	return p, nil
}

// Pid is the agent's process id.
func (p *Process) Pid() int { return p.cmd.Process.Pid }

// Exited is closed when the agent itself exited; Err is then how.
func (p *Process) Exited() <-chan struct{} { return p.exited }

// Err is how the agent exited: nil for status 0, and while it runs.
func (p *Process) Err() error {
	select {
	case <-p.exited:
		return p.err
	default:
		return nil
	}
}

// Log is the end of what the agent wrote to stderr (up to 8 KiB): why it exited, when the
// connection only says that it did. Complete once Exited is closed. It may hold what the agent
// logs of the conversation.
func (p *Process) Log() string { return p.log.String() }

// tail keeps the last bytes written, and passes them on.
type tail struct {
	next io.Writer
	mu   sync.Mutex
	b    []byte
}

const tailSize = 8 << 10

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	t.b = append(t.b, b[max(0, len(b)-tailSize):]...)
	if over := len(t.b) - tailSize; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	t.mu.Unlock()
	if t.next != nil {
		_, _ = t.next.Write(b) // a log that cannot be written does not end the agent
	}
	return len(b), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

// Stop ends the agent and all it started: its stdin is closed, then the group gets SIGTERM, then
// SIGKILL, each after Options.Grace. The end of ctx kills at once. It returns when the group is
// gone; the calls after the first wait for it. Read what is wanted of Stdout before.
func (p *Process) Stop(ctx context.Context) {
	p.stop.Do(func() {
		defer close(p.gone)
		_ = p.Stdin.Close()
		p.wait(ctx, p.exitedOrGone)
		if !p.groupGone() {
			p.group.terminate()
			p.wait(ctx, p.groupGone)
		}
		if !p.groupGone() {
			p.group.kill()
		}
		<-p.exited
		p.group.release()
		_ = p.Stdout.Close()
	})
	<-p.gone
}

func (p *Process) exitedOrGone() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

func (p *Process) groupGone() bool { return p.exitedOrGone() && p.group.gone() }

// wait polls until ok, the grace or ctx's end.
func (p *Process) wait(ctx context.Context, ok func() bool) {
	limit := time.NewTimer(p.grace)
	defer limit.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for !ok() {
		select {
		case <-tick.C:
		case <-limit.C:
			return
		case <-ctx.Done():
			return
		}
	}
}
