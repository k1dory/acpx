package proc

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k1dory/acpx/agents"
)

// The test binary is the agent: ACPX_TEST_AGENT says how it behaves.
func TestMain(m *testing.M) {
	switch os.Getenv("ACPX_TEST_AGENT") {
	case "":
		os.Exit(m.Run())
	case "polite": // echoes until its stdin ends
		fmt.Fprintln(os.Stderr, "log line")
		_, _ = io.Copy(os.Stdout, os.Stdin)
		fmt.Println("bye")
		os.Exit(3)
	case "deaf": // ends on nothing but a kill, with a child that does the same
		signal.Ignore(syscall.SIGTERM)
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), "ACPX_TEST_AGENT=child")
		if err := child.Start(); err != nil {
			panic(err)
		}
		fmt.Println(child.Process.Pid)
		time.Sleep(time.Minute)
	case "leaves": // exits at once; its child stays
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), "ACPX_TEST_AGENT=child")
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			panic(err)
		}
		fmt.Println(child.Process.Pid)
	case "child":
		signal.Ignore(syscall.SIGTERM)
		time.Sleep(time.Minute)
	case "env":
		fmt.Println(os.Getenv("FROM_LAUNCH"), os.Getenv("OVERRIDDEN"))
	}
	os.Exit(0)
}

func start(t *testing.T, how string, grace time.Duration, stderr io.Writer) *Process {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p, err := Start(agents.Launch{Args: []string{exe}, Env: map[string]string{"FROM_LAUNCH": "yes", "OVERRIDDEN": "launch"}},
		Options{Env: append(os.Environ(), "ACPX_TEST_AGENT="+how, "OVERRIDDEN=caller"), Grace: grace, Stderr: stderr})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, stop := context.WithCancel(context.Background())
		stop()
		p.Stop(ctx)
	})
	return p
}

func line(t *testing.T, r io.Reader) string {
	t.Helper()
	s, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(s)
}

// An agent that ends with its stdin is let finish; its last output is there to read.
func TestStopPolitely(t *testing.T) {
	var log bytes.Buffer
	p := start(t, "polite", 10*time.Second, &log)
	if _, err := io.WriteString(p.Stdin, "hello\n"); err != nil {
		t.Fatal(err)
	}
	if err := p.Err(); err != nil {
		t.Fatal(err)
	}
	_ = p.Stdin.Close()
	out, err := io.ReadAll(p.Stdout)
	if err != nil || string(out) != "hello\nbye\n" {
		t.Fatalf("%q %v", out, err)
	}
	begin := time.Now()
	p.Stop(context.Background())
	if time.Since(begin) > 5*time.Second {
		t.Fatal("waited for an agent that had exited")
	}
	if p.Err() == nil || !strings.Contains(p.Err().Error(), "3") || log.String() != "log line\n" || p.Log() != log.String() {
		t.Fatalf("exit %v, log %q", p.Err(), log.String())
	}
	p.Stop(context.Background()) // again
}

// Nothing the agent started outlives Stop, whether it ignores the signals or left before.
func TestStopLeavesNothing(t *testing.T) {
	for _, how := range []string{"deaf", "leaves"} {
		t.Run(how, func(t *testing.T) {
			p := start(t, how, 200*time.Millisecond, io.Discard)
			child, err := strconv.Atoi(line(t, p.Stdout))
			if err != nil {
				t.Fatal(err)
			}
			if !alive(child) {
				t.Fatal("the child does not run")
			}
			begin := time.Now()
			p.Stop(context.Background())
			if d := time.Since(begin); d > 5*time.Second {
				t.Fatalf("took %v", d)
			}
			for deadline := time.Now().Add(5 * time.Second); alive(child); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the child runs on")
				}
			}
		})
	}
}

// The end of the context does not wait for the grace.
func TestStopNow(t *testing.T) {
	p := start(t, "deaf", time.Minute, nil)
	line(t, p.Stdout)
	ctx, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	begin := time.Now()
	p.Stop(ctx)
	if d := time.Since(begin); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	select {
	case <-p.Exited():
	default:
		t.Fatal("not exited")
	}
}

func TestEnvironment(t *testing.T) {
	if got := line(t, start(t, "env", time.Second, nil).Stdout); got != "yes caller" {
		t.Fatalf("got %q", got)
	}
	if _, err := Start(agents.Launch{Args: []string{"acpx-no-such-program"}}, Options{}); err == nil {
		t.Fatal("started nothing")
	}
	if _, err := Start(agents.Launch{}, Options{}); err == nil {
		t.Fatal("started an empty launch")
	}
}

func TestTail(t *testing.T) {
	var l tail
	for i := range 3000 {
		fmt.Fprintf(&l, "line %d\n", i)
	}
	if s := l.String(); len(s) != tailSize || !strings.HasSuffix(s, "line 2999\n") {
		t.Fatalf("%d bytes, …%q", len(s), s[len(s)-20:])
	}
	_, _ = l.Write(bytes.Repeat([]byte("x"), 3*tailSize))
	if s := l.String(); s != strings.Repeat("x", tailSize) {
		t.Fatalf("%d bytes", len(s))
	}
}
