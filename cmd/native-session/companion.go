package main

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// companion is a second process of the harness that its terminal needs, in a
// process group of its own. Only a launch whose adapter asks for one has it;
// kill, stop and watchCompanion do nothing with a nil one.
type companion struct {
	cmd *exec.Cmd
	// done closes once the process was reaped and its group killed.
	done chan struct{}
	// login is told before a kill, as for the terminal (loginSync).
	login *loginSync
	mu    sync.Mutex
	// asked: the supervisor ends it, so its exit is no failure.
	asked bool
}

// Bounds of a companion; tests replace them.
var (
	// companionStart is how long it has to become ready.
	companionStart = 20 * time.Second
	// companionExit is how long it has to exit once asked to.
	companionExit = 5 * time.Second
)

// firstBytes keeps the first 16 KiB written to it, for a failed start, and
// takes the rest without keeping it.
type firstBytes struct{ kept []byte }

func (b *firstBytes) Write(p []byte) (int, error) {
	b.kept = append(b.kept, p[:min(len(p), 16<<10-len(b.kept))]...)
	return len(p), nil
}

// startCompanion starts cmd and waits until ready reports that it serves.
func startCompanion(cmd *exec.Cmd, login *loginSync, ready func() bool) (*companion, error) {
	c := &companion{cmd: cmd, login: login, done: make(chan struct{})}
	output := &firstBytes{}
	cmd.Stdout, cmd.Stderr = output, output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// What it leaves running may hold its output open.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		defer close(c.done)
		_ = cmd.Wait()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}()
	for until := time.Now().Add(companionStart); time.Now().Before(until); {
		if ready() {
			return c, nil
		}
		select {
		case <-c.done:
			return nil, fmt.Errorf("it exited: %s", harness.NativeExitOutput(output.kept, 5))
		case <-time.After(50 * time.Millisecond):
		}
	}
	c.kill()
	<-c.done
	return nil, errors.New("it did not become ready")
}

// expect records that the supervisor ends the companion, and reports whether
// it had already.
func (c *companion) expect() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	asked := c.asked
	c.asked = true
	return asked
}

// expected reports whether the supervisor is ending the companion.
func (c *companion) expected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked
}

// signal sends sig to the companion's group unless it has exited.
func (c *companion) signal(sig syscall.Signal) {
	select {
	case <-c.done:
	default:
		_ = syscall.Kill(-c.cmd.Process.Pid, sig)
	}
}

// kill ends the companion at once, for a forced stop.
func (c *companion) kill() {
	if c == nil {
		return
	}
	c.expect()
	c.login.forced()
	c.signal(syscall.SIGKILL)
}

// stop asks the companion to exit and kills it if it does not in time.
func (c *companion) stop() {
	if c == nil {
		return
	}
	c.expect()
	if c.signal(syscall.SIGTERM); !c.exited(companionExit) {
		c.kill()
		<-c.done
	}
}

// exited waits at most d for the companion's exit.
func (c *companion) exited(d time.Duration) bool {
	select {
	case <-c.done:
		return true
	case <-time.After(d):
		return false
	}
}

// watchCompanion ends the visit when the companion ends by itself: the
// terminal can do nothing without it.
func (s *server) watchCompanion(c *companion) {
	if c == nil {
		return
	}
	<-c.done
	if !c.expect() {
		s.diagnose("The harness's %s process ended by itself", c.cmd.Args[1])
		s.stop(evFail)
	}
}

// endLogin ends the companion and then the login sync, which saves the last
// change that either process made. The terminal has exited.
func (s *server) endLogin() {
	s.mu.Lock()
	c, login := s.companion, s.login
	s.mu.Unlock()
	c.stop()
	login.stop()
}
