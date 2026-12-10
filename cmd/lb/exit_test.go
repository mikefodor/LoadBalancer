//go:build unix

package main

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// childEnv, when set, makes the test binary act as lb: TestMain calls main
// with the arguments in it (separated by newlines) instead of running tests.
// The exit code and signal behavior of main can only be observed from
// another process.
const childEnv = "LB_TEST_CHILD_ARGS"

func TestMain(m *testing.M) {
	if args, ok := os.LookupEnv(childEnv); ok {
		os.Args = append([]string{"lb"}, strings.Split(args, "\n")...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// child is the test binary re-run as lb.
type child struct {
	cmd     *exec.Cmd
	addr    chan string   // the address from the "listening" log line
	stderr  chan struct{} // closed when stderr reaches EOF (the child exited)
	drain   chan struct{} // closed when server.Run logs "shutdown started"
	logTail *strings.Builder
}

func startChild(t *testing.T, args ...string) *child {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), childEnv+"="+strings.Join(args, "\n"))
	pipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	c := &child{cmd: cmd, addr: make(chan string, 1), stderr: make(chan struct{}), drain: make(chan struct{}), logTail: &strings.Builder{}}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-c.stderr
		_ = cmd.Wait()
	})
	go func() {
		defer close(c.stderr)
		draining := false
		sc := bufio.NewScanner(pipe)
		for sc.Scan() {
			line := sc.Text()
			c.logTail.WriteString(line + "\n") // read only after stderr closes
			if !draining && strings.Contains(line, `msg="shutdown started"`) {
				draining = true
				close(c.drain)
			}
			if !strings.Contains(line, "msg=listening") {
				continue
			}
			for f := range strings.FieldsSeq(line) {
				if a, ok := strings.CutPrefix(f, "addr="); ok {
					c.addr <- a
				}
			}
		}
		_, _ = io.Copy(io.Discard, pipe)
	}()
	return c
}

func (c *child) waitAddr(t *testing.T) string {
	t.Helper()
	select {
	case a := <-c.addr:
		return a
	case <-c.stderr:
		t.Fatalf("child exited before listening:\n%s", c.logTail)
	case <-time.After(waitTimeout):
		t.Fatal("child did not log a listening address")
	}
	return ""
}

// waitDrain waits until the child logs that its graceful drain started.
func (c *child) waitDrain(t *testing.T) {
	t.Helper()
	select {
	case <-c.drain:
	case <-c.stderr:
		t.Fatalf("child exited instead of starting a graceful drain:\n%s", c.logTail)
	case <-time.After(waitTimeout):
		t.Fatal("child did not log \"shutdown started\"")
	}
}

// wait waits for the child to exit and returns its status.
func (c *child) wait(t *testing.T) syscall.WaitStatus {
	t.Helper()
	select {
	case <-c.stderr:
	case <-time.After(waitTimeout):
		t.Fatal("child did not exit")
	}
	err := c.cmd.Wait()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	return c.cmd.ProcessState.Sys().(syscall.WaitStatus)
}

func TestMainExitCodes(t *testing.T) {
	t.Parallel()

	t.Run("invalid config exits 1", func(t *testing.T) {
		t.Parallel()
		noPath := baseConfig("http://127.0.0.1:9")
		noPath["health_check"] = map[string]any{"interval": "1h"}
		c := startChild(t, "-config", writeConfig(t, noPath))
		if ws := c.wait(t); ws.Signaled() || ws.ExitStatus() != 1 {
			t.Fatalf("status %v, want exit 1\n%s", ws, c.logTail)
		}
	})

	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String()+" exits 0", func(t *testing.T) {
			t.Parallel()
			be := okBackend(t, "a")
			c := startChild(t, "-config", writeConfig(t, baseConfig(be.URL)))
			c.waitAddr(t)
			if err := c.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			if ws := c.wait(t); ws.Signaled() || ws.ExitStatus() != 0 {
				t.Fatalf("status %v, want exit 0\n%s", ws, c.logTail)
			}
		})
	}
}

func TestSecondSignalKills(t *testing.T) {
	t.Parallel()
	be, inFlight, _, _ := slowBackend(t)
	cfg := baseConfig(be.URL)
	cfg["shutdown_timeout"] = "1m"
	c := startChild(t, "-config", writeConfig(t, cfg))
	addr := c.waitAddr(t)

	// Held in flight, so after the first signal the drain would take 1m.
	waitInFlight(t, inFlight, startSlowGet(addr))

	// The first SIGINT must start a graceful drain, not kill the process.
	if err := c.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	c.waitDrain(t)

	// Keep sending SIGINT: one sent after run's stop() must kill the process
	// instead of being caught. Repeating covers the short gap between the
	// drain starting and stop() restoring default handling.
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(waitTimeout)
	for done := false; !done; {
		if err := c.cmd.Process.Signal(os.Interrupt); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Fatal(err)
		}
		select {
		case <-c.stderr:
			done = true
		case <-tick.C:
		case <-deadline:
			t.Fatal("child still running after repeated SIGINT; a second signal must kill it")
		}
	}
	ws := c.wait(t)
	if !ws.Signaled() || ws.Signal() != syscall.SIGINT {
		t.Fatalf("status %v, want killed by SIGINT\n%s", ws, c.logTail)
	}
}
