package localsetup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/session/home"
)

// startTimeout and stopTimeout bound how long setup waits for the service to
// answer after a start, and to stop answering after a stop. exitTimeout is
// how long it then waits for the process to give up the state directory.
const (
	startTimeout = 2 * time.Minute
	stopTimeout  = time.Minute
	exitTimeout  = 20 * time.Second
)

// ServiceStatus describes the service for one local installation.
type ServiceStatus struct {
	Running bool     `json:"running"`
	PID     int      `json:"pid,omitempty"`
	Socket  string   `json:"socket"`
	Log     string   `json:"log"`
	Active  []string `json:"activeSessions,omitempty"`
	// RestartPending says why the running service still uses earlier
	// settings, until it restarts.
	RestartPending string `json:"restartPending,omitempty"`
	// Error is why the service could not list its sessions, when it answered
	// (Running), or else a problem reaching it other than its not running.
	Error string `json:"error,omitempty"`
	// Proxy is the running service's outgoing proxy, by scheme, host and
	// port only, from the environment of the command that started it.
	Proxy string `json:"proxy,omitempty"`
	// CleanupHeld names the files that keep the running service from deleting
	// what no session needs, and why.
	CleanupHeld string `json:"cleanupHeld,omitempty"`
	// StillRunning lists the sessions that can't be used but whose containers run
	// on after the service stopped.
	StillRunning []string `json:"stillRunning,omitempty"`
	// sessions is the running service's session listing.
	sessions []home.Status
}

// ServiceState asks the control socket for its session list; an answer means
// the gateway listeners and control socket are serving. The answer names the
// service's own process: only the process that owns the state directory's
// stores serves the owner-only socket. A service from an earlier release
// names none; the service.pid file that release's "service start" wrote
// names it instead.
func ServiceState(ctx context.Context, l Layout, c home.Config) ServiceStatus {
	status := ServiceStatus{Socket: home.SocketPath(c.Directory), Log: l.ServiceLog()}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	response, err := home.Call(ctx, status.Socket, home.Request{Action: home.ActionSessions})
	if err != nil {
		// A service that is not running is an ordinary state, not a problem.
		if !errors.Is(err, home.ErrControlUnavailable) {
			status.Error = err.Error()
		}
		if response.PID == 0 {
			return status
		}
	}
	status.Running = true
	status.PID = cmp.Or(response.PID, readPID(l))
	status.Proxy, status.CleanupHeld = response.OutgoingProxy, response.CleanupHeld
	status.RestartPending = PendingRestart(l)
	status.sessions = response.Sessions
	for _, s := range response.Sessions {
		if s.Ownership == "home" && running(s.Phase) {
			status.Active = append(status.Active, s.ID)
		}
	}
	return status
}

// running phases still have, or may have, a worker container.
func running(phase string) bool {
	switch phase {
	case "idle", "cancelled", "retained", "failed", "importing", "damaged", "needs-update", "unusable", "":
		return false
	}
	return true
}

// notReady is why a service that has the control socket can't be used, or nil.
func (s ServiceStatus) notReady() error {
	if s.Error == "" {
		return nil
	}
	if !s.Running {
		return fail("service", fmt.Errorf("a service has the control socket %s but does not answer: %s", s.Socket, s.Error),
			"try again in a minute; if it still does not answer, end its process, sproozi service run")
	}
	return fail("service", fmt.Errorf("the service (process %d) runs but cannot list its sessions: %s", s.PID, s.Error),
		"fix that, then run sproozi service stop --leave-running and sproozi service start")
}

// StartService runs `sproozi service run` detached from the terminal, appending to
// the private log, then waits until the control socket answers.
func StartService(ctx context.Context, l Layout, c home.Config, executable string, timeout time.Duration) (ServiceStatus, error) {
	if status := ServiceState(ctx, l, c); status.Running || status.Error != "" {
		return status, status.notReady()
	}
	if err := privatefs.EnsureDir(l.Logs()); err != nil {
		return ServiceStatus{}, err
	}
	log, err := os.OpenFile(l.ServiceLog(), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return ServiceStatus{}, err
	}
	defer func() { _ = log.Close() }()
	if err = privatefs.Check(l.ServiceLog(), false); err != nil {
		return ServiceStatus{}, err
	}
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return ServiceStatus{}, err
	}
	defer func() { _ = devnull.Close() }()
	// The service starting now reads the current settings.
	if err = os.Remove(l.restartPending()); err != nil && !os.IsNotExist(err) {
		return ServiceStatus{}, err
	}
	cmd := exec.Command(executable, "service", "run", "--config", l.Config())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, log, log
	cmd.Dir = l.Root
	detach(cmd)
	if err = cmd.Start(); err != nil {
		return ServiceStatus{}, fail("service", err, "")
	}
	// The copy that serves names itself to ServiceState; one that finds
	// another service already owning the directory exits.
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.Now().Add(timeout)
	for {
		status := ServiceState(ctx, l, c)
		if status.Running {
			if status.PID > 0 && status.PID != cmd.Process.Pid {
				// Another start's copy serves. This one would take over once that
				// one is stopped, if it hasn't yet looked for another.
				_ = cmd.Process.Kill()
				<-exited
			}
			return status, status.notReady()
		}
		select {
		case err := <-exited:
			return ServiceStatus{}, fail("service", fmt.Errorf("the service exited during startup (%v): %s", err, logTail(l)), "read "+l.ServiceLog())
		case <-ctx.Done():
			return ServiceStatus{}, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return ServiceStatus{}, fail("service", errors.New(strings.TrimSuffix("the service did not become ready: "+status.Error, ": ")), "read "+l.ServiceLog())
		}
	}
}

// StopService stops the home daemon. Active executions keep running within
// their own deadlines unless the caller cancels them first; stopping the
// daemon is never evidence that a container stopped.
func StopService(ctx context.Context, l Layout, c home.Config, leaveRunning bool, timeout time.Duration) (ServiceStatus, error) {
	status := ServiceState(ctx, l, c)
	if !status.Running {
		return status, status.notReady()
	}
	if status.Error != "" && !leaveRunning {
		return status, fail("service", fmt.Errorf("the service can't say which sessions are active: %s", status.Error),
			"pass --leave-running to keep any running without the service")
	}
	if len(status.Active) > 0 && !leaveRunning {
		return status, fail("service", fmt.Errorf("%d session(s) are active: %s", len(status.Active), strings.Join(status.Active, ", ")),
			"stop or cancel them first, or pass --leave-running to keep them running without the service")
	}
	// status.PID is from the answer just received, so the process signalled
	// is the one serving now.
	if status.PID <= 0 {
		return status, fail("service", errors.New("the running service, from an earlier release, does not name its "+
			"process and was not started by sproozi service start"), "stop it where it was started")
	}
	if err := terminate(status.PID); err != nil {
		return status, fail("service", err, "")
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if after := ServiceState(ctx, l, c); !after.Running && after.Error == "" {
			_ = os.Remove(l.ServicePID())
			after.PID = 0
			after.StillRunning = stillRunning(status.sessions)
			return after, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return status, fail("service", errors.New("the service did not stop"), "")
}

// stillRunning lists the sessions that can't be used and have a running container.
func stillRunning(sessions []home.Status) []string {
	var ids []string
	for _, s := range sessions {
		if s.StillRunning {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

func readPID(l Layout) int {
	data, err := privatefs.ReadFile(l.ServicePID(), 64)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || !alive(pid) {
		return 0
	}
	return pid
}

// logTail is the service log's last line that isn't a JSON audit record,
// which is where a startup failure names its cause, or else the log's end.
func logTail(l Layout) string {
	data, err := os.ReadFile(l.ServiceLog())
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-200; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" && !strings.HasPrefix(line, "{") {
			return line
		}
	}
	if len(data) > 1024 {
		data = data[len(data)-1024:]
	}
	return strings.TrimSpace(string(data))
}

// SessionsActiveError reports that the service kept running with its previous
// configuration and credentials because sessions are active.
type SessionsActiveError struct{ Count int }

func (e *SessionsActiveError) Error() string {
	return fmt.Sprintf("%d session(s) are running, so the service keeps its previous settings; to apply the new "+
		"ones and keep the sessions running, run \"sproozi service stop --leave-running\" and \"sproozi service start\"",
		e.Count)
}

// RestartIdle restarts the home daemon so it reads changed configuration or
// credentials, which it loads only at startup. It never restarts over active
// sessions; it reports that the restart is still needed instead.
func RestartIdle(ctx context.Context, l Layout, c home.Config, executable string) (bool, error) {
	status := ServiceState(ctx, l, c)
	if !status.Running || status.Error != "" {
		return false, status.notReady()
	}
	if len(status.Active) > 0 {
		active := &SessionsActiveError{Count: len(status.Active)}
		if err := markRestartPending(l, active.Error()); err != nil {
			return false, err
		}
		return false, active
	}
	if _, err := StopService(ctx, l, c, false, stopTimeout); err != nil {
		return false, err
	}
	if _, err := StartService(ctx, l, c, executable, startTimeout); err != nil {
		return false, err
	}
	return true, nil
}

// restartPending is the file that records why the running service needs a
// restart; starting the service removes it.
func (l Layout) restartPending() string { return filepath.Join(l.Root, restartPendingFile) }

const restartPendingFile = "restart-pending"

func markRestartPending(l Layout, reason string) error {
	return privatefs.Replace(l.Root, restartPendingFile, []byte(reason+"\n"))
}

// PendingRestart is why the running service needs a restart, or "".
func PendingRestart(l Layout) string {
	data, err := privatefs.ReadFile(l.restartPending(), 4096)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// RunningContainers counts running containers attached to the installation's
// network, which includes every worker's network anchor whether or not the
// home daemon is running.
func RunningContainers(ctx context.Context, l Layout) (int, error) {
	inst, err := LoadInstallation(l)
	if err != nil || inst.Network == nil {
		return 0, err
	}
	docker, err := DiscoverDocker(ctx, l.DockerCLI())
	if err != nil {
		return 0, err
	}
	out, err := docker.Output(ctx, nil, "ps", "--quiet", "--filter", "network="+inst.Network.Name)
	if err != nil {
		return 0, fail("docker", err, "")
	}
	return len(strings.Fields(out)), nil
}
