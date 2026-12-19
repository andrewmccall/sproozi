--------------------------- MODULE StopProtocol ---------------------------
(***************************************************************************)
(* The owner's stop of one managed visit on a Kubernetes placement, from   *)
(* the coordinator's Stop to its recorded outcome.                         *)
(*                                                                         *)
(* Promise: a stop ends in exactly one recorded outcome, retained (the     *)
(* conversation kept) or exited (a named failure). unknown-stop is         *)
(* recorded only when the placement got no answer or an error, never for   *)
(* a stop still waiting for its turn, and a stop the supervisor            *)
(* acknowledged, with no network loss, is never unknown-stop and never     *)
(* loses its turn.                                                         *)
(*                                                                         *)
(* Every action names the code it stands for. One action is one step in    *)
(* the code: a step under the supervisor's mutex, one goroutine's wait, or *)
(* one placement call. See SKILL.md in .agents/skills/verify-stop-protocol *)
(* for the coverage record and the sync commit.                            *)
(***************************************************************************)
EXTENDS TLC

CONSTANTS
    \* Current main: TRUE. FALSE replays 3d1241eb^: a stopped quiesce
    \* concluded at once instead of waiting for the client (handle).
    ReplyGrace,
    \* Current main: TRUE. FALSE replays ea67ac41^: the executor answered a
    \* turn still pending as a generic unavailable (profile server fail).
    TurnPendingCode,
    \* What quiesce replies when a forced stop overtook its finish.
    \* "quitting" is current main (1d924314): only a harness that quits
    \* (Codex) is not acknowledged. "all" replays 1d924314^ (3a0eb0d5):
    \* every overtaken stop replies stopping with an error. "ignored"
    \* replays 3a0eb0d5^: every overtaken stop replies stopped.
    Overtaken,
    \* The harnesses whose stop accepts a turn that ended without completing:
    \* a provider error, or the user interrupted it. All three is the current
    \* code (36a8f247, 3ac521cc); {"codex"} replays 36a8f247^, and {} fa1fc8ab^, where
    \* no stop did.
    EndedTurnStops,
    \* Environment: the harnesses whose turn may end without completing.
    EndedTurns,
    \* Environment: the deadline or SIGTERM may force a stop while the
    \* owner's stop runs (main.go stop, deadline.go expire).
    AllowForced,
    \* Environment: the exec stream may lose the quiesce reply once.
    AllowNetDrop

ASSUME ReplyGrace \in BOOLEAN /\ TurnPendingCode \in BOOLEAN
ASSUME Overtaken \in {"quitting", "all", "ignored"}
ASSUME EndedTurnStops \subseteq {"codex", "copilot", "claude"} /\ EndedTurns \subseteq {"codex", "copilot", "claude"}
ASSUME AllowForced \in BOOLEAN /\ AllowNetDrop \in BOOLEAN

VARIABLES
    kind,       \* "codex" quits, proves completion; "copilot" is killed, proves it; "claude" is killed, never proves it
    remote,     \* the home reaches the placement through a cluster executor
    turn,       \* the harness's turn: "running", "complete", or "ended" without completing
    hAlive,     \* the harness process runs
    hEnd,       \* what ended it: "none", "self", "stop" (quiesce's finish), "forced"
    sup,        \* supervisor lifecycle phase (lifecycle.go phases)
    cause,      \* lifecycle cause: "none", "self", "quiesced", "forced"
    watched,    \* the exit watcher (watch) has settled what it saw
    done,       \* conclude closed s.done; serve then returns and PID 1 exits
    proc,       \* the supervisor process, PID 1 of the native container: "running", "exited"
    fpc,        \* forced stop (stop(e)): "idle", "kill", "settle", "done"
    hq,         \* the quiesce handler (handle, quiesce)
    settled,    \* the reply endGracefully decided: "none", "stopped", "error"
    reply,      \* the reply quiesce returned: "none", "stopped", "pending", "error"
    acked,      \* the supervisor decided "stopped" for a harness the stop or a forced kill ended
    req,        \* a quiesce request waits for the handler (the action lock)
    hconn,      \* the handler's connection: "open", or "closed" once the client closed or it broke
    wire,       \* the exec stream's reply: "none", "sent", "delivered", "lost"
    wval,       \* the reply on the stream
    netDropped, \* the network, not the supervisor, lost the stream
    pc,         \* the placement's Stop: "idle", "await", "lostwait", "fence", "done"
    pres,       \* the result Stop will return once fenced: "none", "retained", "exited"
    answer,     \* the quiesce answer, or "lost", behind the coordinator's last refusal
    coord,      \* coordinator phase: "stopping", "unknown-stop", "idle"
    outcome     \* the recorded outcome: "none", "retained", "exited"

vars == <<kind, remote, turn, hAlive, hEnd, sup, cause, watched, done, proc, fpc, hq,
          settled, reply, acked, req, hconn, wire, wval, netDropped, pc, pres, answer, coord, outcome>>

supVars == <<sup, cause, watched, done, settled, acked>>
plVars == <<pc, pres, answer, coord, outcome>>

\* internal/harness/registry.go ProvesCompletion (StateProvesCompletion):
\* Codex's and Copilot's state proves a completed turn; Claude Code's never
\* does.
Kinds == {"codex", "copilot", "claude"}
ProvesCompletion(k) == k \in {"codex", "copilot"}
\* nativeAdapter.quits (launch.go): Codex is asked to quit; Claude Code and
\* Copilot are killed.
Quits(k) == k = "codex"

Phases == {"active", "gated", "finishing", "forcing", "ended"}

TypeOK ==
    /\ kind \in Kinds /\ remote \in BOOLEAN
    /\ turn \in {"running", "complete", "ended"} /\ hAlive \in BOOLEAN
    /\ hEnd \in {"none", "self", "stop", "forced"}
    /\ sup \in Phases /\ cause \in {"none", "self", "quiesced", "forced"}
    /\ watched \in BOOLEAN /\ done \in BOOLEAN /\ proc \in {"running", "exited"}
    /\ fpc \in {"idle", "kill", "settle", "done"}
    /\ hq \in {"idle", "observe", "finishing", "finish", "settle", "reply", "grace", "conclude"}
    /\ settled \in {"none", "stopped", "error"}
    /\ reply \in {"none", "stopped", "pending", "error"} /\ acked \in BOOLEAN
    /\ req \in BOOLEAN /\ hconn \in {"open", "closed"} /\ wire \in {"none", "sent", "delivered", "lost"}
    /\ wval \in {"none", "stopped", "pending", "error"} /\ netDropped \in BOOLEAN
    /\ pc \in {"idle", "await", "lostwait", "fence", "done"}
    /\ pres \in {"none", "retained", "exited"}
    /\ answer \in {"none", "stopped", "pending", "error", "lost"}
    /\ coord \in {"stopping", "unknown-stop", "idle"}
    /\ outcome \in {"none", "retained", "exited"}

\* The owner has asked to stop an active visit: coordinator evFinalize,
\* active -> stopping. The harness runs, its turn running, complete or
\* ended. An ended turn follows an earlier completed one for Claude Code
\* and Copilot: without one the visit is turnless, which is not modelled.
Init ==
    /\ kind \in Kinds /\ remote \in BOOLEAN
    /\ turn \in {"running", "complete"} \cup (IF kind \in EndedTurns THEN {"ended"} ELSE {})
    /\ hAlive = TRUE /\ hEnd = "none"
    /\ sup = "active" /\ cause = "none" /\ watched = FALSE /\ done = FALSE
    /\ proc = "running" /\ fpc = "idle" /\ hq = "idle"
    /\ settled = "none" /\ reply = "none" /\ acked = FALSE
    /\ req = FALSE /\ hconn = "closed" /\ wire = "none" /\ wval = "none" /\ netDropped = FALSE
    /\ pc = "idle" /\ pres = "none" /\ answer = "none"
    /\ coord = "stopping" /\ outcome = "none"

Running == proc = "running"

(***************************************************************************)
(* Harness                                                                 *)
(***************************************************************************)

\* The running turn completes (the harness's own journal or hooks).
HarnessCompletesTurn ==
    /\ hAlive /\ turn = "running"
    /\ turn' = "complete"
    /\ UNCHANGED <<kind, remote, hAlive, hEnd, supVars, proc, fpc, hq, reply, req, hconn, wire, wval, netDropped, plVars>>

\* The running turn ends without completing: a provider error, a rejected
\* key, a spent budget or an interruption (Codex's journal records a
\* task_complete with an error, or turn_aborted; Copilot's a session.error
\* or abort; Claude Code's status record turns idle). A call the harness
\* still retries leaves the turn running. Input is gated, so no later turn
\* starts.
HarnessEndsTurn ==
    /\ hAlive /\ turn = "running" /\ kind \in EndedTurns
    /\ turn' = "ended"
    /\ UNCHANGED <<kind, remote, hAlive, hEnd, supVars, proc, fpc, hq, reply, req, hconn, wire, wval, netDropped, plVars>>

\* The harness exits by itself (the user quit it, or it crashed).
HarnessExitsItself ==
    /\ hAlive
    /\ hAlive' = FALSE /\ hEnd' = "self"
    /\ UNCHANGED <<kind, remote, turn, supVars, proc, fpc, hq, reply, req, hconn, wire, wval, netDropped, plVars>>

\* The turn a stop may end at: nativeAdapter.observe (observeCodexTurn,
\* observeClaudeTurn, observeCopilotTurn). Each also waits a few
\* seconds for a prompt queued behind the turn, or for the turn's last rows
\* (inputSettle, turnlessSettle), a delay not modelled.
StopBoundary == turn = "complete" \/ (turn = "ended" /\ kind \in EndedTurnStops)

(***************************************************************************)
(* Supervisor: cmd/native-session                                         *)
(***************************************************************************)

\* main.go watch: the exit watcher applies evExited under s.mu and
\* concludes only an exit it settled itself (not one a graceful stop owns).
Watch ==
    /\ Running /\ ~hAlive /\ ~watched
    /\ watched' = TRUE
    /\ sup' = CASE sup \in {"active", "gated"} -> "ended"
                [] sup = "finishing"           -> "finishing"
                [] sup = "forcing"             -> "ended"
                [] sup = "ended"               -> "ended"
    /\ cause' = IF sup \in {"active", "gated"} THEN "self" ELSE cause
    /\ done' = (done \/ (sup /= "ended" /\ sup' = "ended"))
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, settled, acked, proc, fpc, hq, reply, req, hconn, wire, wval, netDropped, plVars>>

\* main.go stop(e) for evDeadline (deadline.go expire) or evTerminate
\* (serve's signal handler), step 1: apply e under s.mu. forcedFrom: every
\* phase but ended goes to forcing; a cause decided earlier stays.
ForceBegin ==
    /\ AllowForced /\ Running /\ fpc = "idle"
    /\ fpc' = "kill"
    /\ sup' = IF sup = "ended" THEN "ended" ELSE "forcing"
    /\ cause' = IF sup \in {"forcing", "ended"} THEN cause ELSE "forced"
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, watched, done, settled, acked, proc, hq, reply, req, hconn, wire, wval, netDropped, plVars>>

\* stop(e) step 2: n.Stop kills the process group and waits for it.
ForceKill ==
    /\ Running /\ fpc = "kill"
    /\ fpc' = "settle"
    /\ hAlive' = FALSE
    /\ hEnd' = IF hAlive THEN "forced" ELSE hEnd
    /\ UNCHANGED <<kind, remote, turn, supVars, proc, hq, reply, req, hconn, wire, wval, netDropped, plVars>>

\* stop(e) step 3: apply evExited, then conclude, whatever a graceful stop
\* still has to reply.
ForceSettle ==
    /\ Running /\ fpc = "settle"
    /\ fpc' = "done"
    /\ sup' = "ended"
    /\ done' = TRUE
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, cause, watched, settled, acked, proc, hq, reply, req, hconn, wire, wval, netDropped, plVars>>

\* handle -> quiesce: take the action lock and gateInput. evGate is
\* declared from active and gated (finishing cannot be seen here, since the
\* action lock serialises quiesce); otherwise the reply is the phase with
\* inactiveError.
QAccept ==
    /\ Running /\ req /\ hq = "idle"
    /\ req' = FALSE /\ hconn' = "open"
    /\ IF sup \in {"active", "gated"}
       THEN sup' = "gated" /\ hq' = "observe" /\ UNCHANGED reply
       ELSE reply' = "error" /\ hq' = "reply" /\ UNCHANGED sup
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, cause, watched, done, settled, acked, proc, fpc, wire, wval, netDropped, plVars>>

\* quiesce's loop: observeNativeTurn reads the harness's state and breaks
\* on a turn the stop may end at; otherwise n.Done ends it with an error.
QObserve ==
    /\ Running /\ hq = "observe"
    /\ \/ StopBoundary /\ hq' = "finishing" /\ UNCHANGED reply
       \/ ~StopBoundary /\ ~hAlive /\ reply' = "error" /\ hq' = "reply"
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, proc, fpc, req, hconn, wire, wval, netDropped, plVars>>

\* quiesce's bound (quiesceWait) passes with no turn to end at: reply
\* stopping with Waiting, leaving the harness running with input gated.
QBound ==
    /\ Running /\ hq = "observe" /\ ~StopBoundary /\ hAlive
    /\ reply' = "pending" /\ hq' = "reply"
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, proc, fpc, req, hconn, wire, wval, netDropped, plVars>>

\* finishing(): apply evFinish under s.mu. gated -> finishing; forcing
\* and ended stay.
QFinishing ==
    /\ Running /\ hq = "finishing"
    /\ sup' = IF sup = "gated" THEN "finishing" ELSE sup
    /\ hq' = "finish"
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, cause, watched, done, settled, acked, proc, fpc, reply, req, hconn, wire, wval, netDropped, plVars>>

\* finishTurn -> adapter.finish: Codex is asked to quit and exits; Claude
\* Code is killed. Either waits for the exit. A forced kill may land first.
QFinish ==
    /\ Running /\ hq = "finish"
    /\ hq' = "settle"
    /\ hAlive' = FALSE
    /\ hEnd' = IF hAlive THEN "stop" ELSE hEnd
    /\ UNCHANGED <<kind, remote, turn, supVars, proc, fpc, reply, req, hconn, wire, wval, netDropped, plVars>>

\* endGracefully: apply evFinished under s.mu (finishing -> ended with
\* cause quiesced; forcing -> ended, the forced cause stays), then quiesce
\* chooses its reply. Overtaken is the code at the replayed commit.
QSettle ==
    /\ Running /\ hq = "settle"
    /\ LET newCause == IF sup = "finishing" THEN "quiesced" ELSE cause
           overtaken == newCause = "forced"
           r == IF overtaken /\ (Overtaken = "all" \/ (Overtaken = "quitting" /\ Quits(kind)))
                THEN "error" ELSE "stopped"
       IN /\ sup' = "ended"
          /\ cause' = newCause
          /\ settled' = r
          /\ reply' = r
          /\ acked' = (r = "stopped" /\ hEnd /= "self")
    /\ hq' = "reply"
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, watched, done, proc, fpc, req, hconn, wire, wval, netDropped, plVars>>

\* handle: encoder.Encode(r). A stopped reply then waits for the client to
\* close, within quiesceReplyGrace, before s.conclude(); others return.
QReply ==
    /\ Running /\ hq = "reply"
    /\ wire' = IF wire = "none" THEN "sent" ELSE wire
    /\ wval' = reply
    /\ hq' = IF reply = "stopped" THEN (IF ReplyGrace THEN "grace" ELSE "conclude") ELSE "idle"
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, proc, fpc, reply, req, hconn, netDropped, plVars>>

\* io.Copy(io.Discard, conn) returns once the client closed after reading
\* the reply, or the connection broke. Assumed: the grace (10 s) outlasts
\* delivery on a live stream.
QGrace ==
    /\ Running /\ hq = "grace" /\ hconn = "closed"
    /\ hq' = "conclude"
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, proc, fpc, reply, req, hconn, wire, wval, netDropped, plVars>>

\* s.conclude() closes s.done (once).
QConclude ==
    /\ Running /\ hq = "conclude"
    /\ hq' = "idle" /\ done' = TRUE
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, sup, cause, watched, settled, acked, proc, fpc, reply, req, hconn, wire, wval, netDropped, plVars>>

\* serve: s.done closes the listener and serve returns; PID 1 exits, the
\* native container ends, and the exec stream of any unread reply is cut.
SupervisorExits ==
    /\ Running /\ done
    /\ proc' = "exited"
    /\ req' = FALSE /\ hconn' = "closed"
    /\ wire' = IF pc = "await" /\ wire \in {"none", "sent"} THEN "lost" ELSE wire
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, fpc, hq, reply, wval, netDropped, plVars>>

(***************************************************************************)
(* Transport: the placement's exec of `native-session quiesce`            *)
(***************************************************************************)

\* The control client reads the reply, prints it and exits; the exec
\* stream carries it to the placement while the container runs.
Deliver ==
    /\ pc = "await" /\ wire = "sent" /\ Running
    /\ wire' = "delivered" /\ hconn' = "closed"
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, proc, fpc, hq, reply, req, wval, netDropped, plVars>>

\* The network loses the stream carrying a written reply (at most once).
\* Bound: a loss before the reply is written is not modelled, so a retry
\* never queues behind a quiesce still serving a lost connection.
NetDrop ==
    /\ AllowNetDrop /\ ~netDropped /\ pc = "await" /\ wire = "sent"
    /\ wire' = "lost" /\ netDropped' = TRUE /\ hconn' = "closed"
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, proc, fpc, hq, reply, req, wval, plVars>>

(***************************************************************************)
(* Placement: internal/runtime/kubernetes/placement/lifecycle.go           *)
(* Coordinator: internal/session/coordinator.go stopSource, phase.go       *)
(***************************************************************************)

\* ended(): a native container that ended is graceful only for a harness
\* that proves completion, exit code 0 and no exit report (cause quiesced);
\* anything else is recordExit.
EndedResult == IF ProvesCompletion(kind) /\ cause = "quiesced" THEN "retained" ELSE "exited"

\* stopSource's handling of a Stop error. Remote: profile server fail maps
\* ErrNativeTurnPending to turn_pending (ea67ac41); before it, to a generic
\* unavailable. evTurnPending keeps stopping; anything else evStopUnproven.
Refused(a, err) ==
    LET crossed == IF remote /\ err = "pending" /\ ~TurnPendingCode THEN "error" ELSE err
    IN /\ coord' = IF crossed = "pending" THEN "stopping" ELSE "unknown-stop"
       /\ pc' = "idle" /\ answer' = a
       /\ UNCHANGED <<pres, outcome>>

\* Coordinator stopSource -> Placement.Stop -> quietSource. Retried by the
\* owner (recover) or the work driver from stopping or unknown-stop.
PlStop ==
    /\ pc = "idle" /\ coord \in {"stopping", "unknown-stop"}
    /\ IF proc = "exited"
       THEN /\ pc' = "fence" /\ pres' = EndedResult
            /\ UNCHANGED <<req, hconn, wire>>
       ELSE /\ pc' = "await" /\ req' = TRUE /\ wire' = "none" /\ UNCHANGED <<pres, hconn>>
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, proc, fpc, hq, reply, wval, netDropped, answer, coord, outcome>>

\* QuiesceNative reads the reply. stopped: NativeQuiet. stopping with
\* Waiting: ErrNativeTurnPending. Any other reply: an error. No reply:
\* ErrQuiesceUnacknowledged, which waits for the container's end
\* (endsWithin, lostReplyWait) only for a harness that proves completion.
PlReceive ==
    /\ pc = "await" /\ wire \in {"delivered", "lost"}
    /\ LET a == IF wire = "delivered" THEN wval ELSE "lost"
       IN CASE a = "stopped" -> pc' = "fence" /\ pres' = "retained" /\ UNCHANGED <<answer, coord, outcome>>
            [] a = "pending" -> Refused(a, "pending")
            [] a = "error"   -> Refused(a, "error")
            [] a = "lost" /\ ProvesCompletion(kind) -> pc' = "lostwait" /\ UNCHANGED <<pres, answer, coord, outcome>>
            [] a = "lost"    -> Refused(a, "error")
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, proc, fpc, hq, reply, req, hconn, wire, wval, netDropped>>

PlLostEnded ==
    /\ pc = "lostwait" /\ proc = "exited"
    /\ pc' = "fence" /\ pres' = EndedResult
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, proc, fpc, hq, reply, req, hconn, wire, wval, netDropped, answer, coord, outcome>>

PlLostTimeout ==
    /\ pc = "lostwait" /\ Running
    /\ Refused("lost", "error")
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, proc, fpc, hq, reply, req, hconn, wire, wval, netDropped>>

\* registry.Stop, waitPod until the agent ended, physicalFence, seal, keep,
\* CompleteStop; the coordinator commits evStopped and the visit.
PlFence ==
    /\ pc = "fence" /\ proc = "exited"
    /\ pc' = "done" /\ outcome' = pres /\ coord' = "idle"
    /\ UNCHANGED <<kind, remote, turn, hAlive, hEnd, supVars, proc, fpc, hq, reply, req, hconn, wire, wval, netDropped, pres, answer>>

Finished == outcome /= "none"

System ==
    \/ Watch \/ ForceKill \/ ForceSettle
    \/ QAccept \/ QObserve \/ QBound \/ QFinishing \/ QFinish \/ QSettle \/ QReply \/ QGrace \/ QConclude
    \/ SupervisorExits \/ Deliver
    \/ PlStop \/ PlReceive \/ PlLostEnded \/ PlLostTimeout \/ PlFence

Environment == HarnessExitsItself \/ ForceBegin \/ NetDrop

Next == System \/ HarnessCompletesTurn \/ HarnessEndsTurn \/ Environment \/ (Finished /\ UNCHANGED vars)

\* Every step of the code and the transport is eventually taken while it
\* stays possible, the running turn eventually completes or ends, and the owner
\* repeats a stop that has no outcome. Exits, forced stops and network loss
\* are not assumed.
Fairness ==
    /\ WF_vars(Watch) /\ WF_vars(ForceKill) /\ WF_vars(ForceSettle)
    /\ WF_vars(QAccept) /\ WF_vars(QObserve) /\ WF_vars(QBound) /\ WF_vars(QFinishing)
    /\ WF_vars(QFinish) /\ WF_vars(QSettle) /\ WF_vars(QReply) /\ WF_vars(QGrace)
    /\ WF_vars(QConclude) /\ WF_vars(SupervisorExits) /\ WF_vars(Deliver)
    /\ WF_vars(PlStop) /\ WF_vars(PlReceive) /\ WF_vars(PlLostEnded) /\ WF_vars(PlLostTimeout)
    /\ WF_vars(PlFence)
    /\ WF_vars(HarnessCompletesTurn \/ HarnessEndsTurn)

Spec == Init /\ [][Next]_vars /\ Fairness

(***************************************************************************)
(* Properties                                                              *)
(***************************************************************************)

\* S1 (3d1241eb). A stop the supervisor acknowledged for a harness the stop
\* or a forced kill ended is never unknown-stop and never loses its turn,
\* unless the network lost the reply.
AckedStopIsKept ==
    (acked /\ ~netDropped) => (coord /= "unknown-stop" /\ outcome /= "exited")

\* S2 (ea67ac41). unknown-stop only when the placement got no reply or an
\* error, never for a stop still waiting for its turn.
UnknownStopOnlyWhenUnproven ==
    coord = "unknown-stop" => answer \in {"error", "lost"}

\* S3 (1d924314). Claude Code or Copilot, ended by a kill after its
\* completed turn, is acknowledged even when a forced kill landed first.
KilledTurnAcknowledged ==
    (~Quits(kind) /\ settled /= "none") => settled = "stopped"

\* S4 (3a0eb0d5). A Codex stop that a forced stop overtook is not
\* acknowledged: the reply agrees with the exit report's forced cause.
OvertakenQuitNotAcknowledged ==
    (Quits(kind) /\ settled = "stopped") => cause /= "forced"

\* One outcome, recorded once.
OutcomeRecordedOnce == [][outcome /= "none" => outcome' = outcome]_vars

\* Every stop ends in an outcome.
StopEnds == <>Finished
=============================================================================
