//go:build linux

package reaper

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

// RunInit, in its PID namespace's init, starts this executable again as its
// only child, with the same arguments, environment and standard descriptors,
// and returns that child's exit status and true once it ends: its code, or
// 128 plus the signal that killed it. Meanwhile it forwards each of forward
// to the child, continues the child whenever it is stopped, and reaps every
// child the namespace re-parents to it. It does nothing else, and holds no
// state. In any other process it returns false at once, and the caller runs
// as it would have.
//
// The child is an ordinary process, so a process of the same user can kill
// or stop it, as it cannot PID 1. A killed child ends the container with
// 128 plus the signal; a stopped one is continued (ADR 0094).
func RunInit(forward ...os.Signal) (int, bool) {
	if os.Getpid() != 1 {
		return 0, false
	}
	return supervise("/proc/self/exe", os.Args, forward), true
}

// ReapOrphans, in its PID namespace's init, reaps every child that exits,
// for the life of the process. The caller must start no child process of
// its own: this reaper would take its exit status from whatever waits for
// it. In any other process it does nothing.
func ReapOrphans() {
	if os.Getpid() == 1 {
		go reapForever()
	}
}

// supervise runs argv from path as the only child it starts, as RunInit
// describes, and returns the child's exit status.
func supervise(path string, argv []string, forward []os.Signal) int {
	changed := make(chan os.Signal, 1)
	signal.Notify(changed, unix.SIGCHLD)
	received := make(chan os.Signal, len(forward)+1)
	signal.Notify(received, forward...)
	child, err := syscall.ForkExec(path, argv, &syscall.ProcAttr{Env: os.Environ(), Files: []uintptr{0, 1, 2}})
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "start the supervisor:", err)
		return 1
	}
	for {
		code := -1
		reap(unix.WUNTRACED, func(pid int, status unix.WaitStatus) {
			if pid != child {
				return
			}
			switch {
			case status.Stopped():
				_ = unix.Kill(child, unix.SIGCONT)
			case status.Exited():
				code = status.ExitStatus()
			case status.Signaled():
				code = 128 + int(status.Signal())
			}
		})
		if code >= 0 {
			return code
		}
		select {
		case <-changed:
		case sig := <-received:
			if s, ok := sig.(syscall.Signal); ok {
				_ = unix.Kill(child, s)
			}
		}
	}
}

// reapForever reaps every child that exits, each time one does.
func reapForever() {
	changed := make(chan os.Signal, 1)
	signal.Notify(changed, unix.SIGCHLD)
	for {
		reap(0, func(int, unix.WaitStatus) {})
		<-changed
	}
}

// reap waits, without blocking, for every child whose state has changed,
// stopped ones too when options holds WUNTRACED, and reports each to seen.
// It returns once no child is left to report.
func reap(options int, seen func(pid int, status unix.WaitStatus)) {
	for {
		var status unix.WaitStatus
		pid, err := unix.Wait4(-1, &status, unix.WNOHANG|options, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || pid <= 0 {
			return
		}
		seen(pid, status)
	}
}
