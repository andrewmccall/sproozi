#!/usr/bin/env python3
"""Prove on this computer's Docker engine that a session's work is saved at its
deadline and when the person quits the agent.

It installs Sproozi with `sproozi init` under an isolated HOME and a private
root, with a deterministic local provider, and drives the stock clients of the
image through the real CLI, service, gateway and containers. For Codex, Claude
Code and Copilot each, a session is quit in the middle of a turn that runs a tool,
with the client's own command: its files and conversation are saved, and `resume`
continues both. Other sessions reach their deadline:

- idle: its agent is stopped, its files and conversation are saved and
  `resume` continues both;
- in the middle of a turn that runs a tool: the same, and the saved
  conversation says that its last turn is unfinished;
- idle, with its checkpoint helper paused so that the first save fails: the save
  is repeated and the result is the same as idle;
- with the service stopped, which starts again while the checkpoint helper is
  still held: the same as idle;
- with the service stopped until the helper has ended: the session is stopped,
  says its work is lost and can be resumed from what it started from.

Nobody prompts three more sessions of each client, which end at a deadline, by the
client's own quit command and by `sproozi stop`: the file changed in them is
saved, nothing is said to be lost, and `resume` has it in a new conversation.

No provider is called after a deadline. It takes about 25 minutes, 5 of them
the time the helper is held for, and spends no provider credit. Pass --image with
a local sha256 content ID to skip the image build. With --harness or --skip-lost
the result is "subset passed", never "passed". The report is written to
.local/verification/session-deadline/report.json.
"""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import ssl
import subprocess
import tempfile
import threading
import time

ROOT = Path(__file__).resolve().parents[2]
OUT = ROOT / ".local/verification/session-deadline"
PLACEMENTS = {"codex": "local", "claude-code": "local-claude", "copilot": "local-copilot"}
PORTS = {"codex": 18865, "claude-code": 18875, "copilot": 18885}
QUIT = {"codex": "/quit", "claude-code": "/exit", "copilot": "/exit"}
READY = {"codex": "OpenAI Codex", "claude-code": "bypass permissions on", "copilot": "/ commands"}
FILE = "/workspace/session/workspace/deadline.txt"
# session.SaveGrace: how long the checkpoint helper outlives the deadline.
HELD = 300
# How long each session may run: enough to start it and drive its turns.
SECONDS = 150
CASES = ("quit", "idle", "tool", "retry", "down", "lost", "blank", "blankquit", "blankstop")
# The cases that nobody prompts.
BLANK = ("blank", "blankquit", "blankstop")
# The cases that end before their deadline.
EARLY = ("quit", "blankquit", "blankstop")
# The cases that end in the middle of a turn.
CUT = ("quit", "tool")
# A prompt names its session's case and its turn: FIXTURE-idle-ONE.
PROMPT = re.compile(r"FIXTURE-[a-z]+-(?:ONE|TWO|TOOL)")


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class Provider(BaseHTTPRequestHandler):
    """Answers each prompt with ANSWER-<prompt>, and a TOOL prompt with a tool
    call that outlives the deadline, over the Responses and Messages APIs."""

    protocol_version = "HTTP/1.1"
    kind, requests, lock = "", [], threading.Lock()

    def log_message(self, *_):
        pass

    def reply(self, code, data):
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        models = {"object": "list", "data": [{"id": "gpt-fixture", "object": "model"}]}
        self.reply(200 if self.path.rstrip("/").endswith("/models") else 404, json.dumps(models).encode())

    def body(self):
        if self.headers.get("Transfer-Encoding", "").lower() != "chunked":
            return self.rfile.read(int(self.headers.get("Content-Length", 0)))
        data = b""
        while size := int(self.rfile.readline().split(b";")[0], 16):
            data += self.rfile.read(size)
            self.rfile.readline()
        self.rfile.readline()
        return data

    def stream(self, events):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Connection", "close")
        self.end_headers()
        self.close_connection = True
        for kind, fields in events:
            self.wfile.write(f"event: {kind}\ndata: {json.dumps({'type': kind, **fields})}\n\n".encode())
            self.wfile.flush()

    def do_POST(self):
        text = self.body().decode()
        path = self.path.split("?")[0]
        if not path.endswith(("/responses", "/messages")):
            return self.reply(404, b"{}")
        body = json.loads(text)
        prompts = PROMPT.findall(text.replace("ANSWER-FIXTURE", ""))
        last = prompts[-1] if body.get("tools") and prompts else ""
        with self.lock:
            self.requests.append({"at": time.time(), "harness": self.kind, "last": last, "text": text})
        command = None
        if last.endswith("-TOOL"):
            # Codex takes a long command's output after 30 seconds: run another.
            ran = any(kind in text[text.rindex(last):] for kind in ('"function_call_output"', '"tool_result"'))
            command = "sleep 600" if ran else f"echo half-done >> {FILE}; sleep 600"
        identity = str(time.time_ns())
        answer = "ANSWER-" + last if last else "Fixture"
        if path.endswith("/messages"):
            return self.messages(body, identity, answer, command)
        item = {"id": "msg_" + identity, "type": "message", "status": "completed", "role": "assistant",
                "content": [{"type": "output_text", "text": answer, "annotations": []}]}
        if command:
            name, given = ("exec_command", {"cmd": command, "yield_time_ms": 30000}) if self.kind == "codex" else (
                "bash", {"command": command, "description": "fixture", "initial_wait": 600})
            item = {"id": "fc_" + identity, "type": "function_call", "status": "completed", "call_id": "call_" + identity,
                    "name": name, "arguments": json.dumps(given)}
        usage = {"input_tokens": 10, "output_tokens": 5, "total_tokens": 15,
                 "input_tokens_details": {"cached_tokens": 0}, "output_tokens_details": {"reasoning_tokens": 0}}
        response = {"id": "resp_" + identity, "object": "response", "created_at": int(time.time()), "model": body.get("model")}
        self.stream([("response.created", {"response": {**response, "status": "in_progress", "output": []}}),
                     ("response.output_item.added", {"output_index": 0, "item": item}),
                     ("response.output_item.done", {"output_index": 0, "item": item}),
                     ("response.completed", {"response": {**response, "status": "completed", "output": [item], "usage": usage}})])

    def messages(self, body, identity, answer, command):
        block, empty = {"type": "text", "text": answer}, {"type": "text", "text": ""}
        delta, reason = {"type": "text_delta", "text": answer}, "end_turn"
        if command:
            given = {"command": command, "description": "fixture"}
            block = {"type": "tool_use", "id": "toolu_" + identity, "name": "Bash", "input": given}
            empty, reason = {**block, "input": {}}, "tool_use"
            delta = {"type": "input_json_delta", "partial_json": json.dumps(given)}
        message = {"id": "msg_" + identity, "type": "message", "role": "assistant", "model": body.get("model"), "content": [block],
                   "stop_reason": reason, "stop_sequence": None, "usage": {"input_tokens": 10, "output_tokens": 5}}
        if not body.get("stream"):
            return self.reply(200, json.dumps(message).encode())
        self.stream([("message_start", {"message": {**message, "content": [], "stop_reason": None}}),
                     ("content_block_start", {"index": 0, "content_block": empty}),
                     ("content_block_delta", {"index": 0, "delta": delta}), ("content_block_stop", {"index": 0}),
                     ("message_delta", {"delta": {"stop_reason": reason, "stop_sequence": None}, "usage": {"output_tokens": 5}}),
                     ("message_stop", {})])


def serve(kind, certificate=None):
    server = ThreadingHTTPServer(("127.0.0.1", PORTS[kind]), type("Provider", (Provider,), {"kind": kind}))
    if certificate:
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(*certificate)
        server.socket = context.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()


def until(what, check, limit, every=1.0):
    end = time.monotonic() + limit
    while time.monotonic() < end:
        if value := check():
            return value
        time.sleep(every)
    raise RuntimeError("gave up waiting for " + what)


class Installation:
    """One `sproozi init` installation and the sessions this proof runs in it."""

    def __init__(self, work, harnesses):
        self.work, self.root, self.bin, self.harnesses = work, work / "root", work / "bin", harnesses
        self.env = {"HOME": str(work / "home"), "PATH": f"{self.bin}:{os.environ['PATH']}", "LANG": "C.UTF-8",
                    "KUBECONFIG": str(work / "no-kubeconfig")}
        self.id, self.tui, self.terminals = None, load("native_tui", ROOT / "hack/verify/native-tui.py"), work / "terminals"
        self.terminals.mkdir(mode=0o700)
        self.tui.OUT, self.tui.HELPER = self.terminals, self.bin / "native-pty"

    def sproozi(self, *argv, timeout=400):
        result = subprocess.run([str(self.bin / "sproozi"), *argv, "--root", str(self.root), "--json"], cwd=self.work, env=self.env,
                                stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=timeout)
        if result.returncode != 0:
            raise RuntimeError(f"sproozi {' '.join(argv)} failed: {(result.stdout + result.stderr)[-3000:]}")
        return json.loads(result.stdout)

    def provision(self, image, certificate):
        token = self.work / "token"
        token.write_text("fixture-token\n")
        token.chmod(0o600)
        authority = self.work / "provider-ca.pem"
        shutil.copy(certificate, authority)
        authority.chmod(0o600)
        for kind in self.harnesses:
            secure = kind == "claude-code"
            arguments = ["init", "--harness", kind, "--model", "claude-opus-4-6" if secure else "gpt-fixture",
                         "--provider-url", f"http{'s' if secure else ''}://127.0.0.1:{PORTS[kind]}",
                         "--credential-file", str(token), "--skip-credential-check"]
            arguments += ["--provider-ca-file", str(authority)] if secure else []
            # The image is the installation's: only the first init names it.
            arguments += ["--image", image] if self.id is None else []
            self.id = self.sproozi(*arguments, timeout=1800).get("installation", self.id)

    def status(self, session):
        return self.sproozi("status", session)

    def container(self, allocation, role):
        """The visit's container of that role and whether it runs, or none."""
        rows = subprocess.check_output(["docker", "ps", "--all", "--filter", f"label=sproozi.com/execution={allocation}",
                                        "--format", "{{.Names}} {{.State}}"], text=True).split("\n")
        return next((row.split() for row in rows if row.split(" ")[0].endswith("-" + role)), None)

    def runs(self, session, role):
        found = self.container(session["allocationId"], role)
        return found is not None and found[1] == "running"

    def inside(self, session, script):
        name = self.container(session["allocationId"], "agent")[0]
        return subprocess.run(["docker", "exec", name, "sh", "-c", script], capture_output=True, text=True, timeout=60).stdout

    @contextmanager
    def attached(self, session, kind, name):
        """The session's terminal with the stock client drawn, and its connection.
        It detaches at the end, unless the client has ended."""
        environment = {**self.env, "TERM": "xterm-256color", "COLORTERM": "truecolor"}
        command = [str(self.bin / "sproozi"), "attach", session["id"], "--root", str(self.root)]
        terminal = self.tui.Supervisor(command, self.work, environment, f"{kind}-{name}", self.work)
        try:
            connection = terminal.connect()
            if not terminal.wait_text(READY[kind], 90):
                raise RuntimeError(f"{kind} did not render: {self.tui.clean_terminal(bytes(terminal.data))[-800:]}")
            self.quiet(terminal)
            yield terminal, connection
            if not terminal.rpc("status").get("exited"):
                terminal.command(b"\x1d")
                until("the detach", lambda: terminal.rpc("status").get("exited"), 20, 0.1)
        finally:
            terminal.close()

    def quiet(self, terminal):
        def same():
            size = len(terminal.data)
            time.sleep(1)
            return size == len(terminal.data)
        until("a quiet terminal", same, 60, 0)

    def enter(self, connection, command):
        """Types a command of the client's own."""
        for key in command:
            connection.sendall(key.encode())
            time.sleep(0.1)
        time.sleep(1)
        connection.sendall(b"\r")

    def answer(self, terminal, connection, prompt):
        def drawn():
            # A client that is still opening a chat drops what it is given.
            start = len(terminal.data)
            connection.sendall(b"\x1b[200~" + prompt.encode() + b"\x1b[201~")
            time.sleep(1)
            return prompt in self.tui.clean_terminal(bytes(terminal.data[start:]))
        until("the typed prompt", drawn, 20, 0)
        connection.sendall(b"\r")
        if not terminal.wait_text("ANSWER-" + prompt, 90):
            raise RuntimeError(f"no answer to {prompt}: {self.tui.clean_terminal(bytes(terminal.data))[-800:]}")

    def turn(self, session, kind, prompt, answered=True, leave=None):
        """Submits prompt in the attached stock client and waits for its answer,
        or for its tool to have started. Without a prompt it submits nothing. leave
        quits the client afterwards."""
        with self.attached(session, kind, prompt or session["id"]) as (terminal, connection):
            if prompt and answered:
                self.answer(terminal, connection, prompt)
            elif prompt:
                self.tui.submit(connection, prompt)
                until("the running tool", lambda: "half-done" in self.inside(session, f"cat {FILE}"), 60)
            if leave:
                self.enter(connection, leave)
                until("the client to end", lambda: terminal.rpc("status").get("exited"), 20, 0.1)

    def start(self, kind, case, seconds):
        repository = self.work / f"repo-{kind}-{case}"
        repository.mkdir()
        for command in (["init", "-q"], ["-c", "user.email=v@e", "-c", "user.name=v", "commit", "-q", "--allow-empty", "-m", "init"]):
            subprocess.run(["git", *command], cwd=repository, check=True)
        session = self.sproozi("run", str(repository), "--harness", kind, "--max-duration", f"{seconds}s", "--detach")
        session = until("an active session", lambda: (lambda s: s["phase"] == "active" and s)(self.status(session["id"])), 60)
        if case not in BLANK:
            self.turn(session, kind, f"FIXTURE-{case}-ONE")
        self.inside(session, f"echo work-of-{case} >> {FILE}")
        if case in BLANK:
            self.turn(session, kind, None, leave=QUIT[kind] if case == "blankquit" else None)
        if case == "blankstop":
            self.sproozi("stop", session["id"])
        if case in CUT:
            self.turn(session, kind, f"FIXTURE-{case}-TOOL", answered=False, leave=QUIT[kind] if case == "quit" else None)
        if left(session) <= 0:
            raise RuntimeError(f"{kind} {case}: the deadline passed during its set-up")
        return session

    def settled(self, session, limit):
        return until("the session to be stopped", lambda: (lambda s: s["phase"] in ("retained", "failed") and s)(
            self.status(session["id"])), limit)

    def resumed(self, kind, case, session):
        """What a resumed session's next model request and workspace hold."""
        self.sproozi("resume", session["id"], "--max-duration", "none", "--detach")
        active = until("the resumed session", lambda: (lambda s: s["phase"] == "active" and s)(self.status(session["id"])), 60)
        prompt = f"FIXTURE-{case}-TWO"
        self.turn(active, kind, prompt)
        with Provider.lock:
            request = [r["text"] for r in Provider.requests if r["harness"] == kind and r["last"] == prompt][-1]
        files = self.inside(active, f"cat {FILE}")
        stopped = self.sproozi("stop", session["id"])
        return {"firstTurn": f"ANSWER-FIXTURE-{case}-ONE" in request, "cutTurn": f"FIXTURE-{case}-TOOL" in request,
                "file": files, "stoppedAgain": stopped["phase"] == "retained" and not stopped.get("exit")}

    def remove(self):
        if self.id is None:
            return
        subprocess.run([str(self.bin / "sproozi"), "service", "start", "--root", str(self.root)], env=self.env, capture_output=True)
        try:
            for session in self.sproozi("sessions")["sessions"]:
                if session["phase"] not in ("retained", "failed", "cancelled"):
                    self.sproozi("cancel", session["id"])
        except (RuntimeError, KeyError, subprocess.TimeoutExpired) as err:
            print("Could not cancel every session:", err)
        subprocess.run([str(self.bin / "sproozi"), "service", "stop", "--root", str(self.root), "--leave-running"],
                       env=self.env, capture_output=True)
        subprocess.run(["docker", "network", "rm", "sproozi-" + self.id], capture_output=True)
        for placement in PLACEMENTS.values():
            subprocess.run(["docker", "volume", "rm", f"sproozi-{self.id}-{placement}-login-default"], capture_output=True)


def ends(session):
    # Go writes nanoseconds, and a Z that older versions of Python do not read.
    return datetime.strptime(session["deadline"][:19], "%Y-%m-%dT%H:%M:%S").replace(tzinfo=timezone.utc).timestamp()


def left(session):
    return ends(session) - time.time()


def checked(install, kind, case, session, stopped):
    """Every fact of one case, each true when it holds."""
    exit_, checkpoint = stopped.get("exit") or {}, stopped.get("checkpointInfo") or {}
    facts = {"agentStopped": not install.runs(session, "agent")}
    with Provider.lock:
        # A call that started in the deadline's own second may be recorded after it.
        facts["noCallAfterDeadline"] = not any(r["harness"] == kind and f"FIXTURE-{case}-" in r["last"] and r["at"] > ends(session) + 2
                                               for r in Provider.requests)
    after = install.resumed(kind, case, stopped)
    lost = case == "lost"
    wrote = "" if lost else f"work-of-{case}\n" + ("half-done\n" if case in CUT else "")
    facts.update(files=after["file"] == wrote, conversation=after["firstTurn"] == (not lost and case not in BLANK), resumeStops=after["stoppedAgain"])
    if lost:
        facts["saysLost"] = "is lost" in exit_.get("output", "")
    else:
        facts.update(retained=stopped["phase"] == "retained", atDeadline=bool(exit_.get("deadline")) == (case not in EARLY), nothingLost=not exit_.get("lost"),
                     cutTurn=after["cutTurn"] == (case in CUT))
        if case in BLANK:
            facts["noConversation"] = bool(checkpoint) and not checkpoint.get("threadId")
        # Codex ends its turn itself when it is quit.
        if (kind, case) != ("codex", "quit"):
            facts["interrupted"] = bool(checkpoint.get("interrupted")) == (case in CUT)
    print(f"{kind} {case}: {'ok' if all(facts.values()) else [k for k, v in facts.items() if not v]}", flush=True)
    return {"passed": all(facts.values()), "facts": facts, "exit": exit_, "phase": stopped["phase"]}


def failed_once(install, sessions):
    """Keeps each first save at the deadline from working: a paused helper runs nothing."""
    helpers = {key: install.container(session["allocationId"], "helper")[0] for key, session in sessions.items()}
    time.sleep(max(0, min(left(s) for s in sessions.values()) - 5))
    subprocess.run(["docker", "pause", *helpers.values()], check=True, capture_output=True)
    try:
        for (kind, case), session in sessions.items():
            # The agent is stopped, so nothing is unknown: the session stays stopping, says
            # that the last try failed, and the service tries again.
            until(f"a failed save of {kind} {case}", lambda: (lambda s: s["phase"] == "stopping" and
                                                             "last try failed" in s.get("waiting", ""))(install.status(session["id"])),
                  max(left(session), 0) + 90)
    finally:
        subprocess.run(["docker", "unpause", *helpers.values()], check=True, capture_output=True)


def prove(install, skip_lost):
    cases = {}

    def together(pool, names, seconds):
        started = {(kind, case): pool.submit(install.start, kind, case, seconds) for case in names for kind in install.harnesses}
        return {key: future.result() for key, future in started.items()}

    def finish(pool, sessions, limit):
        stopped = {key: install.settled(session, max(left(session), 0) + limit) for key, session in sessions.items()}
        checks = {key: pool.submit(checked, install, *key, sessions[key], stopped[key]) for key in sessions}
        cases.update({f"{kind}/{case}": future.result() for (kind, case), future in checks.items()})

    def away(pool, case):
        """Sessions whose deadline passes while no service runs."""
        sessions = together(pool, [case], SECONDS)
        install.sproozi("service", "stop", "--leave-running")
        time.sleep(max(left(s) for s in sessions.values()) + 10)
        for (kind, _), session in sessions.items():
            if install.runs(session, "agent") or not install.runs(session, "helper"):
                raise RuntimeError(f"{kind} {case}: with no service, the agent must stop at the deadline and its helper be held")
        return sessions

    with ThreadPoolExecutor(max_workers=3) as pool:
        # The service runs: its exit sweep saves each session.
        finish(pool, together(pool, ["quit"], 10 * SECONDS), 120)
        finish(pool, together(pool, ["blankquit", "blankstop"], 10 * SECONDS), 120)
        finish(pool, together(pool, ["idle", "tool"], SECONDS), 120)
        finish(pool, together(pool, ["blank"], SECONDS), 120)
        sessions = together(pool, ["retry"], SECONDS)
        failed_once(install, sessions)
        finish(pool, sessions, 120)
        sessions = away(pool, "down")
        install.sproozi("service", "start")
        finish(pool, sessions, 120)
        if not skip_lost:
            sessions = away(pool, "lost")
            until("every helper to end", lambda: not any(install.runs(s, "helper") for s in sessions.values()), HELD + 60, 5)
            if early := [kind for (kind, _), s in sessions.items() if -left(s) < HELD]:
                raise RuntimeError(f"the helper ended before its time: {early}")
            install.sproozi("service", "start")
            finish(pool, sessions, 120)
    return cases


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--image", help="native image content ID")
    parser.add_argument("--harness", action="append", choices=list(PLACEMENTS), help="only this harness; repeatable")
    parser.add_argument("--skip-lost", action="store_true", help="leave out the case that waits for the helper to end")
    args = parser.parse_args()
    prepared(OUT, args.image, args.harness or list(PLACEMENTS), lambda install: prove(install, args.skip_lost),
             {f"{kind}/{case}" for kind in PLACEMENTS for case in CASES})


def prepared(out, image, harnesses, prove, whole):
    """Runs prove on an installation of its own and writes its report to out. It
    passed when every case did, and those are whole."""
    shutil.rmtree(out, ignore_errors=True)
    out.mkdir(parents=True)
    work = Path(tempfile.mkdtemp(prefix="spz-", dir="/tmp")).resolve()
    work.chmod(0o700)
    for name in ("home", "bin"):
        (work / name).mkdir(mode=0o700)
    report = {"revision": subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip(),
              "dirty": bool(subprocess.check_output(["git", "status", "--porcelain"], cwd=ROOT, text=True).strip()), "result": "failed"}
    install = Installation(work, harnesses)
    try:
        for target, name in [("./cmd/sproozi", "sproozi"), ("./hack/verify/native-pty", "native-pty")]:
            subprocess.run(["go", "build", "-o", str(work / "bin" / name), target], cwd=ROOT, check=True)
        certificate, key = work / "provider.crt", work / "provider.key"
        subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-keyout", str(key),
                        "-out", str(certificate), "-days", "1", "-subj", "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1"],
                       check=True, capture_output=True)
        for kind in install.harnesses:
            serve(kind, (certificate, key) if kind == "claude-code" else None)
        if not image:
            tag = "docker.io/sproozi-local-verify/native:verify"
            subprocess.run(["docker", "buildx", "bake", "-f", "hack/release/docker-bake.hcl", "native", "--load",
                            "--set", f"native.tags={tag}"], cwd=ROOT, check=True, capture_output=True)
            image = subprocess.check_output(["docker", "image", "inspect", "--format", "{{.Id}}", tag], text=True).strip()
        report["image"] = image
        install.provision(image, certificate)
        report["cases"] = prove(install)
        if all(case["passed"] for case in report["cases"].values()):
            report["result"] = "passed" if set(report["cases"]) == whole else "subset passed"
    finally:
        install.remove()
        if report["result"] == "failed":
            for source in (install.terminals, install.root / "logs"):
                if source.is_dir():
                    shutil.copytree(source, out / source.name)
        (out / "report.json").write_text(json.dumps(report, indent=2) + "\n")
        shutil.rmtree(work, ignore_errors=True)
    print(json.dumps({key: report[key] for key in ("result", "revision", "dirty")} | {"report": str(out / "report.json")}))
    if report["result"] == "failed":
        raise SystemExit(1)


if __name__ == "__main__":
    main()
