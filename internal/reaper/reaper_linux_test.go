//go:build linux

package reaper

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// These tests run the reaper without a PID namespace: the test binary starts
// itself as a child subreaper (PR_SET_CHILD_SUBREAPER), to which orphans are
// re-parented as they are to a namespace's PID 1. They build only on Linux.

// roleVariable selects what a re-executed test binary does; childVariable
// selects what the supervised child does.
const (
	roleVariable  = "SPROOZI_REAPER_TEST_ROLE"
	childVariable = "SPROOZI_REAPER_TEST_CHILD"
	// orphans is how many orphans a child leaves.
	orphans = 20
	// orphanScript leaves orphans that exit soon after their parent.
	orphanScript = `i=0; while [ $i -lt 20 ]; do sh -c 'sleep 0.05 & exit 0'; i=$((i+1)); done`
	settle       = 2 * time.Second
)

func TestMain(m *testing.M) {
	switch os.Getenv(roleVariable) {
	case "init":
		subreaper()
		_ = os.Setenv(roleVariable, "child")
		os.Exit(supervise("/proc/self/exe", os.Args, []os.Signal{syscall.SIGTERM, syscall.SIGINT}))
	case "child":
		os.Exit(child(os.Getenv(childVariable)))
	case "reaper":
		subreaper()
		go reapForever()
		// Started without a waiter: the reaper takes it, and the orphans it
		// leaves.
		if _, err := syscall.ForkExec("/bin/sh", []string{"sh", "-c", orphanScript},
			&syscall.ProcAttr{Env: os.Environ(), Files: []uintptr{0, 1, 2}}); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		testutil.Eventually(settle, func() bool { return zombies(os.Getpid()) == 0 && len(children(os.Getpid())) == 0 })
		fmt.Println("zombies", zombies(os.Getpid()), "children", len(children(os.Getpid())))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func subreaper() {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

// child is the supervised process: it exits with a code, kills itself, or
// leaves orphans, says it is ready and waits for a forwarded signal.
func child(mode string) int {
	switch mode {
	case "exit":
		return 7
	case "killed":
		// A SIGKILL a process sends itself ends it before kill returns.
		_ = unix.Kill(os.Getpid(), unix.SIGKILL)
		return 1
	}
	received := make(chan os.Signal, 1)
	signal.Notify(received, syscall.SIGTERM, syscall.SIGINT)
	if err := exec.Command("/bin/sh", "-c", orphanScript).Run(); err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Println("ready", os.Getpid())
	fmt.Println("got", <-received)
	return 3
}

// stat is a process's state and parent from /proc, or "" for one that is gone.
func stat(pid int) (string, int) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", 0
	}
	fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	if len(fields) < 2 {
		return "", 0
	}
	parent, _ := strconv.Atoi(fields[1])
	return fields[0], parent
}

// children lists the processes whose parent is pid, with their states.
func children(pid int) map[int]string {
	out := map[int]string{}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if state, parent := stat(n); parent == pid {
			out[n] = state
		}
	}
	return out
}

// zombies counts the zombies whose parent is pid.
func zombies(pid int) int {
	n := 0
	for _, state := range children(pid) {
		if state == "Z" {
			n++
		}
	}
	return n
}

// started is a re-executed init and the lines its child prints.
type started struct {
	cmd   *exec.Cmd
	lines *bufio.Scanner
}

func startInit(t *testing.T, mode string) started {
	t.Helper()
	cmd := exec.Command("/proc/self/exe", "-test.run=^$")
	cmd.Env = append(os.Environ(), roleVariable+"=init", childVariable+"="+mode)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return started{cmd: cmd, lines: bufio.NewScanner(out)}
}

// ready reads the child's "ready PID" line and returns its PID.
func (s started) ready(t *testing.T) int {
	t.Helper()
	if !s.lines.Scan() {
		t.Fatalf("the child never said it was ready: %v", s.lines.Err())
	}
	pid, err := strconv.Atoi(strings.TrimPrefix(s.lines.Text(), "ready "))
	if err != nil {
		t.Fatalf("unexpected child output %q", s.lines.Text())
	}
	return pid
}

// exit waits for the init and returns its exit code and the rest of the
// child's output.
func (s started) exit(t *testing.T) (int, string) {
	t.Helper()
	var rest []string
	for s.lines.Scan() {
		rest = append(rest, s.lines.Text())
	}
	err := s.cmd.Wait()
	if _, ok := err.(*exec.ExitError); err != nil && !ok {
		t.Fatal(err)
	}
	return s.cmd.ProcessState.ExitCode(), strings.Join(rest, "\n")
}

// Every orphan re-parented to the init is reaped once it exits: the init is
// left with its child alone.
func TestInitReapsOrphans(t *testing.T) {
	s := startInit(t, "wait")
	child := s.ready(t)
	initPID := s.cmd.Process.Pid
	alone := func() bool { c := children(initPID); _, ok := c[child]; return ok && len(c) == 1 }
	if !testutil.Eventually(settle, alone) {
		t.Errorf("the init still has %d processes besides its child, %d of them zombies, after its %d orphans exited",
			len(children(initPID))-1, zombies(initPID), orphans)
	}
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	if code, _ := s.exit(t); code != 3 {
		t.Errorf("init exited %d, want the child's 3", code)
	}
}

// The init exits with its child's code, or 128 plus the signal that killed it.
func TestInitExitsWithItsChildsStatus(t *testing.T) {
	for mode, want := range map[string]int{"exit": 7, "killed": 128 + int(unix.SIGKILL)} {
		if code, out := startInit(t, mode).exit(t); code != want {
			t.Errorf("child %s: init exited %d, want %d (%s)", mode, code, want, out)
		}
	}
}

// Each signal the supervisor stops on reaches the child.
func TestInitForwardsStopSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		s := startInit(t, "wait")
		s.ready(t)
		_ = s.cmd.Process.Signal(sig)
		code, out := s.exit(t)
		if code != 3 || out != "got "+sig.String() {
			t.Errorf("%v: init exited %d with child output %q", sig, code, out)
		}
	}
}

// A stopped child is continued, so a stop request still reaches it.
func TestInitContinuesAStoppedChild(t *testing.T) {
	s := startInit(t, "wait")
	pid := s.ready(t)
	if err := unix.Kill(pid, unix.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	continued := func() bool { state, _ := stat(pid); return state != "T" && state != "t" }
	if !testutil.Eventually(settle, continued) {
		t.Fatal("the stopped child was never continued")
	}
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	if code, out := s.exit(t); code != 3 || out != "got terminated" {
		t.Errorf("init exited %d with child output %q", code, out)
	}
}

// The checkpoint helper's reaper reaps every child that exits.
func TestReaperReapsEveryExitedChild(t *testing.T) {
	cmd := exec.Command("/proc/self/exe", "-test.run=^$")
	cmd.Env = append(os.Environ(), roleVariable+"=reaper")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "zombies 0 children 0" {
		t.Errorf("reaper reported %q", got)
	}
}

// Outside a namespace's init, neither reaper does anything.
func TestOnlyPIDOneReaps(t *testing.T) {
	if os.Getpid() == 1 {
		t.Skip("the test binary is PID 1")
	}
	if _, init := RunInit(syscall.SIGTERM); init {
		t.Fatal("RunInit ran outside PID 1")
	}
}
