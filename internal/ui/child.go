package ui

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/kirillleventcov/catdrop/internal/engine"
)

// CommandFunc builds the command for one child: args are catdrop's own
// arguments, after the program name, and env is added to the environment.
// Tests replace it with a fake child.
type CommandFunc func(args, env []string) *exec.Cmd

// invitationEnv is where a child reads the invitation from when it is given
// '-'. An invitation is a secret, and a command line can be read by every
// user of the machine; a process's environment only by its owner.
const invitationEnv = "CATDROP_INVITATION"

// ExecCommand returns a CommandFunc that runs the program at exe.
func ExecCommand(exe string) CommandFunc {
	return func(args, env []string) *exec.Cmd {
		cmd := exec.Command(exe, args...)
		cmd.Env = append(baseEnv(), env...)
		return cmd
	}
}

// baseEnv is this process's environment without an invitation of its own, so
// that one can never reach a child it was not meant for.
func baseEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, invitationEnv+"=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// child is one running catdrop process.
type child struct {
	cmd    *exec.Cmd
	gen    int
	stderr *tailBuffer
	done   chan struct{} // closed when the process has exited

	mu     sync.Mutex
	stdin  io.WriteCloser
	closed bool
}

// send writes one control instruction to the child.
func (c *child) send(msg any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("the transfer is stopping")
	}
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

// closeInput closes the child's stdin, which a child started with --control
// takes as the instruction to stop the way Ctrl-C would: a sender drains and
// its invitation stops working, a download keeps what has arrived.
func (c *child) closeInput() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		c.stdin.Close()
	}
}

func (c *child) kill() {
	if c.cmd.Process != nil {
		c.cmd.Process.Kill()
	}
}

func (c *child) exited() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// startChild starts the child for t with args, and watches it until it exits.
// The caller holds s.mu.
func (s *Server) startChild(t *Transfer, args, env []string) error {
	cmd := s.opts.Command(args, env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return err
	}
	tail := &tailBuffer{max: 8 << 10}
	cmd.Stderr = tail
	detach(cmd)
	if err := cmd.Start(); err != nil {
		stdin.Close()
		return err
	}
	t.gen++
	t.sawEnd = false
	t.stopRequested = false
	c := &child{cmd: cmd, gen: t.gen, stdin: stdin, stderr: tail, done: make(chan struct{})}
	s.children[t.ID] = c
	s.wg.Add(1)
	go s.watch(t, c, stdout)
	return nil
}

// watch applies the child's events to t until it exits, then records the end
// if the child did not report one itself.
func (s *Server) watch(t *Transfer, c *child, stdout io.Reader) {
	defer s.wg.Done()
	sc := bufio.NewScanner(stdout)
	// An offer of many files is one long line.
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		var ev engine.Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil || ev.Event == "" {
			continue
		}
		s.mu.Lock()
		if t.gen == c.gen {
			t.apply(ev)
			if ev.Event == engine.EvManifest && t.Kind == KindGet && t.autoAccept != "" {
				dir := t.autoAccept
				t.autoAccept = ""
				t.Dir = dir
				t.Phase = PhaseReceiving
				go c.send(controlMsg{Cmd: "accept", Dir: dir})
			}
			s.touch(t)
		}
		s.mu.Unlock()
	}
	// Drain whatever is left so the child never blocks on a full pipe.
	io.Copy(io.Discard, stdout)
	err := c.cmd.Wait()
	close(c.done)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.children[t.ID] == c {
		delete(s.children, t.ID)
	}
	if t.gen != c.gen {
		return
	}
	if !t.sawEnd {
		switch {
		case t.stopRequested:
			t.finish(engine.ReasonInterrupted, "", "")
		default:
			msg := lastLine(c.stderr.String())
			if msg == "" && err != nil {
				msg = "catdrop stopped unexpectedly (" + err.Error() + ")"
			}
			if msg == "" {
				msg = "catdrop stopped without saying why"
			}
			t.finish(engine.ReasonError, msg, "")
		}
	}
	t.Stopping = false
	s.touch(t)
}

// stopChild asks the child of transfer id to stop, and kills it if it has
// not gone after the grace period. The caller holds s.mu.
func (s *Server) stopChild(t *Transfer) {
	c := s.children[t.ID]
	if c == nil {
		return
	}
	t.stopRequested = true
	t.Stopping = true
	s.touch(t)
	if t.Kind == KindGet && t.Phase == PhaseOffered {
		// Declining is not an interruption: say so, then let it go.
		c.send(controlMsg{Cmd: "cancel"})
	}
	c.closeInput()
	grace := s.opts.StopGrace
	go func() {
		select {
		case <-c.done:
		case <-time.After(grace):
			c.kill()
		}
	}()
}

// controlMsg is one instruction to a child, as its --control reads them.
type controlMsg struct {
	Cmd string `json:"cmd"`
	Dir string `json:"dir,omitempty"`
}

// lastLine returns the last thing a child said on stderr, without the
// "catdrop: " every line of it starts with.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		l = strings.TrimPrefix(l, "catdrop: ")
		l = strings.TrimPrefix(l, "WARNING: ")
		return l
	}
	return ""
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}
