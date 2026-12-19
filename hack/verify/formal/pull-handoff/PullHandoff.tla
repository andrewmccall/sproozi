---------------------------- MODULE PullHandoff ----------------------------
(***************************************************************************)
(* "sproozi pull": the one-way transfer of a stopped session from its      *)
(* cluster executor to one of several homes (local installations) that      *)
(* share one cluster credential.                                           *)
(*                                                                         *)
(* Promise: at most one home ever holds the session as its own and runs    *)
(* it. A home that repeats its own pull, after any lost reply or restart,  *)
(* finishes it. A pull never claimed can be replaced by another home's,    *)
(* and then never claims.                                                  *)
(*                                                                         *)
(* Every action names the code it stands for. One action is one step in    *)
(* the code: a request leaving, the executor's answer under the session's  *)
(* lock with one saved record, or the home saving its entry. See SKILL.md  *)
(* in .agents/skills/verify-pull-handoff for the coverage record, the      *)
(* bounds and the sync commit.                                             *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Homes,
    \* Homes that start on a release up to v0.3.1, whose CLI derived a pull's
    \* operation from the session alone, so that all of them send "shared".
    \* Each may be upgraded at any time.
    OldHomes,
    \* The code: TRUE. FALSE drops "r.Pulled && r.Transfer != operation"
    \* (Owner.export): another operation replaces a pull already claimed.
    ClaimIsFinal,
    \* The code: TRUE. FALSE drops "claim && r.Transfer != operation"
    \* (Owner.export): a pull that was replaced can still claim.
    ClaimNeedsBinding,
    \* The code: TRUE. FALSE: rm of an importing session deletes the entry
    \* without asking the executor (removeUnfinishedPull).
    RemoveAsks,
    \* Environment: how many abandoned requests may still be on their way,
    \* to reach the executor at any later time.
    MaxLate

ASSUME /\ OldHomes \subseteq Homes /\ MaxLate \in Nat
       /\ {ClaimIsFinal, ClaimNeedsBinding, RemoveAsks} \subseteq BOOLEAN

VARIABLES
    transfer,   \* executor record: Transfer, "none" or the bound operation
    pulled,     \* executor record: Pulled
    removed,    \* executor: the removal mark
    old,        \* the homes still on the old release
    st,         \* home entry: "none", "importing" (Claimed false), "claimed"
    op,         \* home entry: Operation, "none" without an entry
    call,       \* each home's request in flight: <<kind, operation, reply>>
    late,       \* abandoned requests still on their way: <<kind, operation>>
    \* History, for the properties only.
    ran,        \* the homes that resumed the session
    gone,       \* the homes that removed a session they held as their own
    replaced    \* operations another pull replaced and that did not begin again

vars == <<transfer, pulled, removed, old, st, op, call, late, ran, gone, replaced>>
executor == <<transfer, pulled, removed, replaced>>
home == <<old, st, op, ran, gone>>

Kinds == {"begin", "claim", "rmclaim"}
Ops == Homes \cup {"shared"}
Idle == <<"idle", "none", "none">>

\* Service.pullOperation; on an old release, the CLI's derivation.
Own(h) == IF h \in old THEN "shared" ELSE h

TypeOK ==
    /\ transfer \in Ops \cup {"none"} /\ pulled \in BOOLEAN /\ removed \in BOOLEAN
    /\ old \subseteq OldHomes /\ ran \subseteq Homes /\ gone \subseteq Homes /\ replaced \subseteq Ops
    /\ st \in [Homes -> {"none", "importing", "claimed"}] /\ op \in [Homes -> Ops \cup {"none"}]
    /\ call \in [Homes -> {Idle} \cup (Kinds \X Ops \X {"sent", "ok", "refused"})]
    /\ late \subseteq Kinds \X Ops /\ Cardinality(late) <= MaxLate

Init ==
    /\ transfer = "none" /\ pulled = FALSE /\ removed = FALSE
    /\ old = OldHomes /\ st = [h \in Homes |-> "none"] /\ op = [h \in Homes |-> "none"]
    /\ call = [h \in Homes |-> Idle] /\ late = {}
    /\ ran = {} /\ gone = {} /\ replaced = {}

(*************************** The executor **********************************)

\* Owner.export: begin binds the operation, claim also records Pulled. The
\* checks and the one saved record are under the session's lock.
Accepts(kind, o) ==
    /\ ~removed
    /\ ClaimIsFinal => ~(pulled /\ transfer # o)
    /\ (kind # "begin" /\ ClaimNeedsBinding) => transfer = o

Export(kind, o) ==
    /\ IF Accepts(kind, o)
         THEN /\ transfer' = o
              /\ pulled' = (pulled \/ kind # "begin")
              /\ replaced' = IF kind = "begin" THEN (replaced \cup ({transfer} \ {"none"})) \ {o}
                                               ELSE replaced
         ELSE UNCHANGED <<transfer, pulled, replaced>>
    /\ UNCHANGED removed

Answer(h) ==
    /\ call[h][3] = "sent"
    /\ Export(call[h][1], call[h][2])
    /\ call' = [call EXCEPT ![h][3] = IF Accepts(call[h][1], call[h][2]) THEN "ok" ELSE "refused"]
    /\ UNCHANGED <<home, late>>

\* A request its home gave up on reaches the executor; nobody reads the reply.
AnswerLate ==
    \E r \in late:
        /\ Export(r[1], r[2])
        /\ late' = late \ {r}
        /\ UNCHANGED <<home, call>>

\* Owner.Remove, asked by "sproozi rm ID --cluster" on home h: a session being
\* pulled is refused, and a pulled one unless h holds it (pullFinishedHere).
RemoveRemote(h) ==
    /\ ~removed
    /\ transfer = "none" \/ (pulled /\ st[h] = "claimed")
    /\ removed' = TRUE
    /\ UNCHANGED <<transfer, pulled, replaced, home, call, late>>

(*************************** The homes *************************************)

Send(h, kind, o) ==
    /\ call[h] = Idle
    /\ call' = [call EXCEPT ![h] = <<kind, o, "sent">>]
    /\ UNCHANGED <<executor, home, late>>

\* Service.Pull without an entry.
Begin(h) == st[h] = "none" /\ Send(h, "begin", Own(h))

\* Service.reachPullSource begins a recorded pull again, with its operation.
BeginAgain(h) == st[h] = "importing" /\ Send(h, "begin", op[h])

\* claimPull, from Pull or, as "rmclaim", from rm: the entry's own operation.
Claim(h) == st[h] = "importing" /\ Send(h, "claim", op[h])
RemoveImporting(h) ==
    /\ st[h] = "importing"
    /\ IF RemoveAsks
         THEN Send(h, "rmclaim", op[h])
         ELSE /\ call[h] = Idle
              /\ st' = [st EXCEPT ![h] = "none"] /\ op' = [op EXCEPT ![h] = "none"]
              /\ UNCHANGED <<executor, old, ran, gone, call, late>>

\* The reply arrives and the home saves its entry.
Receive(h) ==
    /\ call[h][3] \in {"ok", "refused"}
    /\ call' = [call EXCEPT ![h] = Idle]
    /\ LET kind == call[h][1]
           ok == call[h][3] = "ok"
           next == CASE kind = "begin" /\ st[h] = "none" /\ ok -> "importing"
                     [] kind # "begin" /\ ok -> "claimed"
                     [] kind = "rmclaim" /\ ~ok -> "none"
                     [] OTHER -> st[h]
       IN /\ st' = [st EXCEPT ![h] = next]
          /\ op' = [op EXCEPT ![h] = IF next = "none" THEN "none" ELSE call[h][2]]
    /\ UNCHANGED <<executor, old, ran, gone, late>>

\* The connection breaks or the service stops before it saved the reply. A
\* request not yet answered is lost, or arrives later.
GiveUp(h) ==
    /\ call[h] # Idle
    /\ call' = [call EXCEPT ![h] = Idle]
    /\ \/ UNCHANGED late
       \/ /\ call[h][3] = "sent" /\ Cardinality(late) < MaxLate
          /\ late' = late \cup {<<call[h][1], call[h][2]>>}
    /\ UNCHANGED <<executor, home>>

\* Service.Resume, and Service.Remove, of a session this home owns.
Resume(h) ==
    /\ st[h] = "claimed" /\ call[h] = Idle /\ h \notin ran
    /\ ran' = ran \cup {h}
    /\ UNCHANGED <<executor, old, st, op, gone, call, late>>
RemoveOwned(h) ==
    /\ st[h] = "claimed" /\ call[h] = Idle
    /\ st' = [st EXCEPT ![h] = "none"] /\ op' = [op EXCEPT ![h] = "none"]
    /\ gone' = gone \cup {h}
    /\ UNCHANGED <<executor, old, ran, call, late>>

\* The new release's service starts on the old one's entries.
Upgrade(h) ==
    /\ h \in old /\ call[h] = Idle
    /\ old' = old \ {h}
    /\ UNCHANGED <<executor, st, op, ran, gone, call, late>>

Next ==
    \/ AnswerLate
    \/ \E h \in Homes:
        \/ Begin(h) \/ BeginAgain(h) \/ Claim(h) \/ RemoveImporting(h)
        \/ Answer(h) \/ Receive(h) \/ GiveUp(h)
        \/ Resume(h) \/ RemoveOwned(h) \/ RemoveRemote(h) \/ Upgrade(h)

Spec == Init /\ [][Next]_vars

(*************************** Properties ************************************)

\* At most one home holds the session as its own.
OneOwner == Cardinality({h \in Homes: st[h] = "claimed"}) <= 1

\* The conversation is never continued on two homes, not even in turn.
NoFork == Cardinality(ran) <= 1

\* A pull that another one replaced never takes the session.
ReplacedPullNeverClaims == pulled => transfer \notin replaced

\* A session handed over is held by the home it went to, finished or still
\* importing, unless that home removed it as its own. Only without late
\* requests: a late claim can follow rm (see SKILL.md).
HandedOverIsHeld ==
    pulled => \/ gone # {}
              \/ \E h \in Homes: st[h] = "claimed" \/ (st[h] = "importing" /\ op[h] = transfer)

(* Reached states: each configuration reach-* claims one never happens and  *)
(* must fail, which shows that the passing runs get that far.               *)

\* One home replaced another's pull, claimed and resumed; the other one's rm
\* is refused the session.
NeverRefused ==
    ~\E a, b \in Homes: b \in ran /\ st[a] = "importing" /\ call[a] = <<"rmclaim", op[a], "refused">>

\* A home repeats a claim the executor recorded and whose reply was lost.
NeverRepeated ==
    ~\E h \in Homes: pulled /\ st[h] = "importing" /\ call[h] = <<"claim", transfer, "sent">>

\* A pull that the old release began is granted to the new one: a home is
\* upgraded only between requests, so the new release sent this claim.
NeverFinishedAfterUpgrade ==
    ~\E h \in Homes \ old: st[h] = "importing" /\ call[h] = <<"claim", "shared", "ok">>
=============================================================================
