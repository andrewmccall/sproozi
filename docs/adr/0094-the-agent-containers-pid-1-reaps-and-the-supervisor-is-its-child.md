# 0094: The agent container's PID 1 reaps, and the supervisor is its child

Status: accepted
Date: 2026-12-05

Extends [ADR 0072](0072-the-managed-harness-contract.md): it changes which
process is the managed sandbox's PID 1, not what the supervisor does.

## Problem and constraints

A process whose parent exits is re-parented to its PID namespace's PID 1.
When it exits, only PID 1 can wait for it; until then it stays a zombie, and
a zombie counts against the container's process limit. A harness's tools
leave such processes routinely: `cmd &` or `nohup` in a shell that then
exits, or Git's detached `gc --auto`.

The [supervisor](../../GLOSSARY.md#supervisor) was PID 1 of the agent
container on both runtimes, and waited only for the harness it started:

- Docker: the agent container's entrypoint is `native-session serve
  --bootstrap`, with no `--init` (`internal/runtime/docker/managed_engine.go`),
  and the native image installs no init.
- Kubernetes: the agent container's command is `native-session serve`
  (`internal/runtime/kubernetes/managed.go`), and a sandbox Pod must not
  share its process namespace (`shareProcessNamespace` is refused as unsafe),
  so each container has its own PID 1.
- The checkpoint helper's container runs `checkpoint hold` as PID 1 on both
  runtimes, and the placement runs its commands (`capture-stopped`,
  `prepare`, which run Git) in that container.

Nothing in either binary reaped. Run as PID 1 of a Linux container with
`--pids-limit 64`, the supervisor's own terminal (`nativepty`) over a
stand-in harness that leaves 200 short-lived orphans kept 56 zombies, and
144 of the harness's 200 forks failed with "Resource temporarily
unavailable". With 50 orphans and the limit at 1024, all 50 stayed zombies
after the harness ended. A `checkpoint hold` stand-in given the same orphans
through `docker exec` filled its limit the same way (143 failed forks). Local
setup gives the agent container 256 processes and the helper 128, and the
placement accepts at most 1024; the supervisor's and the harness's own
threads count against the same limit. On Kubernetes the node's process
limit applies. How often the pinned clients leave orphans was not measured,
since that needs a real provider; each one that exits costs one entry for
the rest of the visit.

## Decision

1. **The agent container's PID 1 starts the supervisor again as its only
   child.** When `native-session serve` finds itself PID 1 on Linux, it
   starts its own executable (`/proc/self/exe`) with the same arguments,
   environment and standard descriptors, and then only:
   - forwards SIGTERM and SIGINT, the signals `serve` stops on (one list,
     `stopSignals`, serves both);
   - waits with `wait4(-1, WUNTRACED)`, reaping every child, and sends
     SIGCONT to the supervisor whenever it reports it stopped;
   - exits with the supervisor's exit code, or 128 plus the signal that
     killed it.

   It logs nothing but a failure to start the child, reads no
   configuration and holds no state. In any other process (not PID 1, or
   not Linux: tests, macOS, a caller that runs `serve` directly) `serve`
   runs as before. The code is `internal/reaper` (`RunInit`).
2. **The checkpoint helper reaps in place.** `checkpoint hold` starts no
   child process of its own, so as PID 1 on Linux it reaps every child that
   exits, sharing the reaping loop (`ReapOrphans`). If it ever starts a
   child, that child's exit status would be taken from its waiter: it then
   needs the re-exec of decision 1 instead.
3. **Nothing outside the binaries changes.** The container command, the
   image, the Pod spec and the Docker placement's `VerifyManaged` comparison
   are unchanged, so containers created before the change keep running and
   verify; only a container started after it gets the reaper.

### Signals and the terminal

Other signals reach PID 1 as before: SIGHUP to the container ended the
supervisor with code 2 and now ends PID 1 with code 2, which ends the
container either way. Neither runtime gives the agent container a TTY: the
Docker placement creates it without `-t` and the Pod spec sets no `tty`, so
PID 1 has no controlling terminal before or after, and the supervisor stays
in PID 1's session and process group. The harness runs in its own session on
the terminal `nativepty` opens, and `attach` reaches that terminal through
the supervisor's socket (`docker exec --interactive native-session attach`),
so attaching is unchanged.

### What the harness gains

PID 1 ignores SIGKILL and SIGSTOP sent from inside its namespace. The
supervisor was PID 1, so the harness, which runs as the same user, could not
kill or stop it: `kill -KILL 1` and `kill -STOP 1` from the harness had no
effect. The supervisor is now an ordinary process of that user, and the
harness can signal it. Both were shown in a container:

- **Killed.** `kill -KILL <supervisor>` ended the container with code 137.
  No exit report is written, so the runtime sees a crashed visit, by the
  same path as an agent container killed for memory. On Docker the
  placement's `Exited` observes the container stopped, and the stop records
  the container's exit code with no cause (`recordExit`). On Kubernetes the
  agent container is terminated and never restarted; `Exited` reports it
  ended and `ended` records the code from the container's status and its
  logs. Only that session's visit is affected. The login store it may have
  been writing is safe: its lock is the store file's own `flock`, which the
  kernel releases with the process, and `writeStore` leaves the old login,
  the new one, or a file that is not a login, which readers leave alone. The
  harness could already lock or write that file itself, since it is mounted
  in the container for the same user.
- **Stopped.** PID 1 sees the supervisor stop and continues it at once
  (shown: its state was running again within 0.3 seconds), so a harness
  cannot freeze the stop protocol, the deadline or the exit report.

The harness cannot reach PID 1, which still ignores both signals, holds no
state and does nothing a signal could redirect.

## Alternatives

- **A reaper inside the supervisor.** The supervisor stays PID 1 and, on
  SIGCHLD, waits only for zombies it did not start. It cannot wait for any
  child (`wait4(-1)`): Go waits for an `exec.Cmd` through a process file
  descriptor, and a reaper that took the harness's status first would leave
  `cmd.Wait` failing and the exit code -1. Every place the supervisor starts
  a child (the harness in `nativepty`, `codex debug models --bundled` in
  `cmd/native-session/launch.go`) would register its PID under a lock held
  across `Start`, which the reaper also takes. About 60 lines and a guard
  test; it keeps the supervisor immune to the harness's signals, but every
  future child start must follow the rule, and one that does not loses its
  exit status silently.
- **`docker run --init`.** Docker's own init reaps and forwards signals, but
  `VerifyManaged` must then check `HostConfig.Init`, so containers created
  before the change fail verification, and it depends on the engine
  shipping `docker-init`. Kubernetes has no equivalent: sharing the Pod's
  process namespace, which makes the pause container PID 1, is refused for
  isolation, so Kubernetes would need an init in the image and a different
  container command. Two mechanisms for two runtimes.

## Tradeoffs and consequences

- The harness can kill or stop the supervisor (see above). Killing it ends
  its own session as a crash; stopping it has no lasting effect.
- PID 1 is one more Go process: a few more tasks against the container's
  process limit and a few MiB.
- Tests of the reaper build only on Linux. They run the re-executed test
  binary as a child subreaper (`PR_SET_CHILD_SUBREAPER`), to which orphans
  are re-parented as they are to PID 1, so CI needs no PID namespace.
- Measured again with the change, in the same container with
  `--pids-limit 64` and 200 orphans: no zombies and no failed forks, for the
  agent container and for the `checkpoint hold` stand-in.

## Revisit when

- A runtime gives the container its own init, as a Kubernetes Pod would if
  process-namespace sharing were allowed.
- `checkpoint hold` needs to start a child process (decision 2).
- The supervisor stops on another signal: add it to `stopSignals`, which
  forwards it too.
- The harness's ability to kill its supervisor matters, for example if the
  supervisor holds state another session depends on.

## Links

- `internal/reaper`, `cmd/native-session/main.go` (`stopSignals`, `main`),
  `cmd/checkpoint/helper.go` (`hold`)
- Tests: `internal/reaper/reaper_linux_test.go`
- [Harnesses reference](../reference/harnesses.md)
