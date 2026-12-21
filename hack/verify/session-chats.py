#!/usr/bin/env python3
"""Prove on this computer's Docker engine that a session keeps every chat that a
person had in it, and all the work that can be kept, through any number of stops.

It installs Sproozi as session-deadline.py does, with a deterministic local
provider, and drives the stock Codex, Claude Code and Copilot of the image through
the real CLI, service, gateway and containers:

- chats: a first chat, another one (/new, or /clear in Claude Code), a fork of that
  one, and back to the first. After a stop and a resume the first is open, the others
  are in the client's own list, and each goes on with its own messages. The same after
  another stop and resume;
- files: nobody prompts. A merge stopped at a conflict, names that differ only in
  case and commits on another branch. A plain stop names the merge and stops nothing;
  stop --anyway saves the rest. Stopped again without a prompt, and again with one;
- gone: every container is killed, as after a computer's restart, in a
  first visit and in a later one. Their volume is still there, so a new helper saves
  the work: nothing is called lost, and the session resumes with all of it;
- removed: the same with the containers removed, as docker container prune does, and
  in the later visit their volume too. Only that visit's work, whose volume is gone,
  is called lost, and the session resumes from its last save. A session in that state
  can also be cancelled;
- killed: only the agent's container is killed. Its files and its chat are saved all
  the same, nothing is called lost, and resume opens that chat.

It takes about 15 minutes and spends no provider credit. Pass --image with a local
sha256 content ID to skip the image build. With --harness or --case the result is
"subset passed", never "passed". The report is written to
.local/verification/session-chats/report.json.
"""

import argparse
from concurrent.futures import ThreadPoolExecutor
import importlib.util
import json
from pathlib import Path
import re
import subprocess

ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("session_deadline", ROOT / "hack/verify/session-deadline.py")
base = importlib.util.module_from_spec(spec)
spec.loader.exec_module(base)

base.PROMPT = re.compile(r"FIXTURE-[a-z]+-[A-Z]+")
WORKSPACE = "/workspace/session/workspace"
ANOTHER = {"codex": "/new", "claude-code": "/clear", "copilot": "/new"}
FORK = {"codex": "/fork", "claude-code": "/branch", "copilot": "/fork"}
UUID = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}")


def holding(install, session, text):
    """The IDs of the chats with that text in them."""
    found = install.inside(session, f"cd /workspace/session && grep -rlF --include='*.jsonl' {text} . --exclude-dir=workspace")
    return {match.group() for match in map(UUID.search, found.split()) if match}


def request(kind, prompt):
    with base.Provider.lock:
        return [r["text"] for r in base.Provider.requests if r["harness"] == kind and r["last"] == prompt][-1]


def has(kind, prompt, yes, no=()):
    text = request(kind, prompt)
    return all("ANSWER-" + p in text for p in yes) and not any("ANSWER-" + p in text for p in no)


def active(install, session):
    return base.until("an active session", lambda: (lambda s: s["phase"] == "active" and s)(install.status(session)), 90)


def began(install, kind, case):
    repository = install.work / f"repo-{kind}-{case}"
    repository.mkdir()
    for command in (["init", "-q"], ["-c", "user.email=v@e", "-c", "user.name=v", "commit", "-q", "--allow-empty", "-m", "init"]):
        subprocess.run(["git", *command], cwd=repository, check=True)
    return active(install, install.sproozi("run", str(repository), "--harness", kind, "--max-duration", "none", "--detach")["id"])


def resumed(install, session):
    install.sproozi("resume", session, "--max-duration", "none", "--detach")
    return active(install, session)


def refused(install, *argv):
    """The message of a command that must fail."""
    try:
        install.sproozi(*argv)
    except RuntimeError as err:
        return str(err)
    return ""


def chats(install, kind):
    one, two, three, back = (f"FIXTURE-chats-{word}" for word in ("ONE", "TWO", "FORK", "BACK"))
    session = began(install, kind, "chats")
    ids, seen = {}, set()
    with install.attached(session, kind, "chats") as (terminal, connection):
        for command, prompt in ((None, one), (ANOTHER[kind], two), (FORK[kind], three)):
            if command:
                start = len(terminal.data)
                install.enter(connection, command)
                install.quiet(terminal)
                if b"Where should the " in terminal.data[start:]:
                    # Codex asks, and the first answer is the workspace.
                    connection.sendall(b"\r")
                    install.quiet(terminal)
            install.answer(terminal, connection, prompt)
            install.quiet(terminal)
            new = holding(install, session, prompt) - seen
            ids[prompt] = new.pop() if len(new) == 1 else None
            seen |= holding(install, session, "FIXTURE-chats")
        install.enter(connection, f"/resume {ids[one]}")
        install.quiet(terminal)
        install.answer(terminal, connection, back)
        install.quiet(terminal)
    facts = {"threeChats": len({i for i in ids.values() if i}) == 3, "wentBack": has(kind, back, [one], [two])}
    # What each chat holds, and nothing of the others.
    own = {one: ([one, back], [two, three]), two: ([two], [one, three]), three: ([two, three], [one, back])}
    said = {one: [one, back], two: [two], three: [two, three]}
    for visit in ("SECOND", "THIRD"):
        stopped = install.sproozi("stop", session["id"])
        opens = (stopped.get("checkpointInfo") or {}).get("threadId") or stopped.get("threadId")
        # The chat used last: in the second visit that is the fork.
        last = one if visit == "SECOND" else three
        facts[f"stopped{visit}"] = stopped["phase"] == "retained" and not stopped.get("exit") and opens == ids[last]
        session = resumed(install, session["id"])
        with install.attached(session, kind, f"chats-{visit}") as (terminal, connection):
            # The client's own list names the other chats.
            install.enter(connection, "/resume")
            install.quiet(terminal)
            screen = install.tui.clean_terminal(bytes(terminal.data)).rsplit("/resume", 1)[-1]
            # A client names a chat by its first prompt or its last one.
            facts[f"listed{visit}"] = all(any(p in screen for p in said[chat]) for chat in ids if chat != last)
            connection.sendall(b"\x1b")
            install.quiet(terminal)
            for number, chat in enumerate([last] + [p for p in (two, one, three) if p != last] + ([three] if last != three else [])):
                if number:
                    install.enter(connection, f"/resume {ids[chat]}")
                    install.quiet(terminal)
                prompt = f"FIXTURE-chats-{visit}{'ABCDE'[number]}"
                said[chat].append(prompt)
                install.answer(terminal, connection, prompt)
                install.quiet(terminal)
                facts[f"{visit}-{chat.rsplit('-')[-1]}-{number}"] = has(kind, prompt, *own[chat])
    install.sproozi("stop", session["id"])
    return facts


MERGE = f"""cd {WORKSPACE} && git config user.email v@e && git config user.name v &&
echo base > shared && git add shared && git commit -qm base && git checkout -qb theirs && echo theirs > shared && git commit -qam theirs &&
git checkout -q - && echo ours > shared && git commit -qam ours && echo upper > README.md && echo lower > readme.md &&
ln -s shared link && git add README.md readme.md link && git commit -qm names; git merge -q theirs; echo done"""


def files(install, kind):
    session = began(install, kind, "files")
    facts = {"prepared": install.inside(session, MERGE).strip().endswith("done")}
    told = refused(install, "stop", session["id"])
    facts["refused"] = "unfinished merge" in told and "--anyway" in told and install.status(session["id"])["phase"] == "active"
    stopped = install.sproozi("stop", session["id"], "--anyway")
    facts["stopped"] = stopped["phase"] == "retained" and not stopped.get("exit") and "unfinished merge" in json.dumps(stopped.get("omitted"))

    def whole(name):
        seen = install.inside(session, f"cd {WORKSPACE} && cat README.md readme.md shared; git log --format=%s --all; git show HEAD:link")
        facts[name] = all(part in seen for part in ("upper", "lower", "<<<<<<<", "ours", "theirs", "names")) and seen.endswith("shared")
    session = resumed(install, session["id"])
    whole("files")
    # The merge starts again and is finished, and the link is put back.
    install.inside(session, f"cd {WORKSPACE} && git checkout -q -f && (git merge -q theirs; echo merged > shared; git commit -qam merged)")
    stopped = install.sproozi("stop", session["id"], "--anyway")
    facts["stoppedWithoutAPrompt"] = stopped["phase"] == "retained" and not stopped.get("exit")
    session = resumed(install, session["id"])
    facts["merged"] = install.inside(session, f"cd {WORKSPACE} && git log -1 --format=%s%p && cat shared").endswith("merged\n")
    install.turn(session, kind, "FIXTURE-files-ONE")
    install.sproozi("stop", session["id"], "--anyway")
    session = resumed(install, session["id"])
    stopped = install.sproozi("stop", session["id"], "--anyway")
    facts["stoppedAChatWithoutAPrompt"] = stopped["phase"] == "retained" and not stopped.get("exit")
    session = resumed(install, session["id"])
    install.turn(session, kind, "FIXTURE-files-TWO")
    facts["chat"] = has(kind, "FIXTURE-files-TWO", ["FIXTURE-files-ONE"])
    install.sproozi("stop", session["id"], "--anyway")
    return facts


def containers(session):
    """The containers of the session's present visit, and no others."""
    return subprocess.check_output(["docker", "ps", "--all", "--quiet", "--filter",
                                    f"label=sproozi.com/execution={session['allocationId']}"], text=True).split()


def volumes(rows):
    """The volumes that only these containers have."""
    mounts = subprocess.check_output(["docker", "inspect", "--format", "{{range .Mounts}}{{println .Name}}{{end}}", *rows], text=True)
    return sorted({name for name in mounts.split() if name.startswith("spz-")})


def removed(install, kind):
    facts = gone(install, kind, "removed")
    session = began(install, kind, "removed-cancel")
    subprocess.run(["docker", "rm", "--force", *containers(session)], check=True, capture_output=True)
    install.sproozi("cancel", session["id"])
    facts["cancelled"] = not containers(session)
    return facts


def gone(install, kind, case="gone"):
    session = began(install, kind, case)
    facts = {}

    def lose(name):
        rows = containers(session)
        # The agent's home and workspace are on a volume that only these containers have.
        held = volumes(rows)
        subprocess.run(["docker", "kill", *rows] if case == "gone" else ["docker", "rm", "--force", *rows], capture_output=True)
        if case == "removed" and name == "laterVisit":
            facts["volumeRemoved"] = len(held) == 1 and subprocess.run(["docker", "volume", "rm", *held], capture_output=True).returncode == 0
        told = refused(install, "stop", session["id"], "--anyway")
        stopped = install.status(session["id"])
        lost = "lost" in (stopped.get("exit") or {}).get("output", "")
        if case == "removed" and name == "laterVisit":
            # The volume is gone: nothing of that visit could be saved, which the session calls failed.
            facts[name] = stopped["phase"] in ("retained", "failed") and lost
        else:
            # A new helper on the same volume saved it.
            facts[name] = stopped["phase"] == "retained" and not lost
        if not facts[name]:
            print(f"{kind} {name}: {told} {json.dumps(stopped)}", flush=True)
    install.inside(session, f"echo never-saved > {WORKSPACE}/first")
    lose("firstVisit")
    session = resumed(install, session["id"])
    install.turn(session, kind, f"FIXTURE-{case}-ONE")
    install.inside(session, f"echo saved > {WORKSPACE}/second")
    install.sproozi("stop", session["id"])
    session = resumed(install, session["id"])
    install.turn(session, kind, f"FIXTURE-{case}-TWO")
    install.inside(session, f"echo never-saved > {WORKSPACE}/third")
    lose("laterVisit")
    session = resumed(install, session["id"])
    kept = "saved\nfirst\nthird\n" if case == "gone" else "saved\nfirst\n"
    facts["lastSave"] = install.inside(session, f"cd {WORKSPACE} && cat second; ls third first 2>/dev/null") == kept
    install.turn(session, kind, f"FIXTURE-{case}-THREE")
    if case == "gone":
        facts["chat"] = has(kind, f"FIXTURE-{case}-THREE", [f"FIXTURE-{case}-ONE", f"FIXTURE-{case}-TWO"])
    else:
        facts["chat"] = has(kind, f"FIXTURE-{case}-THREE", [f"FIXTURE-{case}-ONE"], [f"FIXTURE-{case}-TWO"])
    install.sproozi("stop", session["id"])
    return facts


def killed(install, kind):
    session = began(install, kind, "killed")
    with install.attached(session, kind, "killed") as (terminal, connection):
        install.answer(terminal, connection, "FIXTURE-killed-ONE")
        install.quiet(terminal)
    install.inside(session, f"echo saved > {WORKSPACE}/kept")
    agent = subprocess.check_output(["docker", "ps", "--format", "{{.Names}}", "--filter", "name=-agent$",
                                     "--filter", f"label=sproozi.com/execution={session['allocationId']}"], text=True).split()
    subprocess.run(["docker", "kill", *agent], check=True, capture_output=True)
    ended = base.until("the killed agent's save", lambda: (lambda s: s["phase"] in ("retained", "failed") and s)(install.status(session["id"])), 120)
    facts = {"killedOne": len(agent) == 1,
             # The phase says how the agent ended: it was killed.
             "saved": bool((ended.get("checkpointInfo") or {}).get("threadId")) and "lost" not in json.dumps(ended.get("exit") or {}).lower()}
    if not facts["saved"]:
        print(f"{kind} killed: {json.dumps(ended)}", flush=True)
    session = resumed(install, session["id"])
    facts["files"] = install.inside(session, f"cat {WORKSPACE}/kept") == "saved\n"
    install.turn(session, kind, "FIXTURE-killed-TWO")
    facts["chat"] = has(kind, "FIXTURE-killed-TWO", ["FIXTURE-killed-ONE"])
    install.sproozi("stop", session["id"])
    return facts


CASES = {"chats": chats, "files": files, "gone": gone, "removed": removed, "killed": killed}


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--image", help="native image content ID")
    parser.add_argument("--harness", action="append", choices=list(base.PLACEMENTS), help="only this harness; repeatable")
    parser.add_argument("--case", action="append", choices=list(CASES), help="only this case; repeatable")
    args = parser.parse_args()

    def prove(install):
        def run(kind, case):
            try:
                facts, problem = CASES[case](install, kind), ""
            except (RuntimeError, AssertionError, subprocess.SubprocessError) as err:
                facts, problem = {"ended": False}, str(err)[-1500:]
            print(f"{kind} {case}: {'ok' if all(facts.values()) else [k for k, v in facts.items() if not v]} {problem}", flush=True)
            return {"passed": all(facts.values()), "facts": facts, "problem": problem}
        with ThreadPoolExecutor(max_workers=3) as pool:
            done = {}
            for case in args.case or CASES:
                started = {kind: pool.submit(run, kind, case) for kind in install.harnesses}
                done.update({f"{kind}/{case}": future.result() for kind, future in started.items()})
        return done
    base.prepared(ROOT / ".local/verification/session-chats", args.image, args.harness or list(base.PLACEMENTS), prove,
                  {f"{kind}/{case}" for kind in base.PLACEMENTS for case in CASES})


if __name__ == "__main__":
    main()
