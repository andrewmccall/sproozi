#!/usr/bin/env python3
"""Prove `sproozi remote` for Claude Code in a cluster, offline.

Sets up the kit's throwaway cluster and local installation with try.sh, both
against vendor.py and an invented sign-in, then drives the real CLI, executor,
gateway and sandbox through every step, and deletes them.

usage: prove.py WORK_DIRECTORY EVIDENCE_DIRECTORY [--keep] [--only NAME ...]
"""
import argparse
import fcntl
import json
import os
from pathlib import Path
import pty
import re
import select
import struct
import subprocess
import sys
import termios
import threading
import time

HERE = Path(__file__).resolve().parent
TRY, RENDER = HERE.parent / "try.sh", HERE.parent / "render.py"
SESSIONS, AGENTS = "sproozi-claude-sessions", "sproozi-agents"
LINK = "https://claude.ai/code/session_0123456789abcdefghijABCD"
PORT = 18795
UNITS = 5_000_000  # The cluster policy's, in render.py.
CLUSTER = ["--cluster", "--repository", "sproozi", "--harness", "claude-code"]

# Asks the gateway, as the agent could, for the remote-control requests with
# the agent's own sign-in. Prints each status, never the sign-in.
PROBE = r"""
import glob, json, os, ssl, urllib.error, urllib.request
for name in glob.glob("/proc/[0-9]*/environ"):
    try: env = dict(v.split("=", 1) for v in open(name, "rb").read().decode(errors="replace").split("\0") if "=" in v)
    except OSError: continue
    if "CLAUDE_CONFIG_DIR" in env and "HTTPS_PROXY" in env: break
else: raise SystemExit("no Claude Code process")
token = json.load(open(env["CLAUDE_CONFIG_DIR"] + "/.credentials.json"))["claudeAiOauth"]["accessToken"]
opener = urllib.request.build_opener(urllib.request.ProxyHandler({"https": env["HTTPS_PROXY"]}),
    urllib.request.HTTPSHandler(context=ssl.create_default_context(cafile=env["NODE_EXTRA_CA_CERTS"])))
result = {}
create = {"title": "probe", "bridge": {}, "tags": ["remote-control-repl"],
          "idempotency_key": "11111111-1111-4111-8111-111111111111", "config": {"cwd": "/workspace", "model": "probe"}}
for method, path, body in [("GET", "/api/oauth/profile", None), ("POST", "/v1/code/sessions", create),
                           ("GET", "/v1/code/sessions/cse_Probe1/worker/events/stream", None),
                           ("POST", "/v1/code/sessions/cse_Probe1/worker/events", {"worker_epoch": 1, "events": []})]:
    request = urllib.request.Request("https://api.anthropic.com" + path, method=method,
        data=None if body is None else json.dumps(body, separators=(",", ":")).encode(),
        headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"})
    try: result[method + " " + path] = opener.open(request, timeout=15).status
    except urllib.error.HTTPError as error: result[method + " " + path] = error.code
print(json.dumps(result))
"""
IN_VENDOR = r"""
import ssl, sys, urllib.request
data = sys.argv[2].encode() if len(sys.argv) > 2 else None
print(urllib.request.urlopen(urllib.request.Request("https://127.0.0.1:%s/lab/" + sys.argv[1], data=data),
      context=ssl._create_unverified_context(), timeout=10).read().decode())
"""


class Lab:
    def __init__(self, work, evidence):
        self.work, self.out, self.failures, self.vendor = work, evidence, [], None
        self.env = {"SPROOZI_TRY_NAME": "remote-proof", **os.environ, "SPROOZI_TRY_DIR": str(work),
                    "SPROOZI_TRY_LAB": "1"}
        self.out.mkdir(parents=True, exist_ok=True)

    def check(self, name, ok, detail=""):
        print(("PASS " if ok else "FAIL ") + name + ("" if ok else "\n     " + str(detail)[-2500:]), flush=True)
        if not ok:
            self.failures.append(name)
        return ok

    def sproozi(self, *args, timeout=700):
        r = subprocess.run([str(self.work / "sproozi"), *args], capture_output=True, text=True, timeout=timeout,
                           stdin=subprocess.DEVNULL)
        print("$ sproozi %s   (exit %d)\n%s%s" % (" ".join(args), r.returncode, r.stdout, r.stderr), flush=True)
        return r

    def kubectl(self, *args, given=None, check=True):
        r = subprocess.run(["kubectl", "--kubeconfig", str(self.work / "admin.kubeconfig"), *args], input=given,
                           capture_output=True, text=True, timeout=700)
        if check and r.returncode:
            raise RuntimeError(" ".join(args[:6]) + ": " + r.stderr)
        return r.stdout.strip()

    def lab(self, where, path, text=None):
        """Asks the cluster's fake vendor, or the local one, through its /lab."""
        script, args = IN_VENDOR % (8443 if where == "cluster" else PORT), [path] + ([] if text is None else [text])
        if where == "cluster":
            return json.loads(self.kubectl("-n", "sproozi-fixture", "exec", "deploy/claude-fixture", "--",
                                           "python3", "-c", script, *args))
        return json.loads(subprocess.run([sys.executable, "-c", script, *args], capture_output=True, text=True,
                                         check=True, timeout=30).stdout)

    def state(self, where="cluster"):
        return self.lab(where, "state")

    def phone(self, text, where="cluster"):
        self.lab(where, "phone", text)

    def prompted(self, text, where="cluster", seconds=60):
        return until(lambda: any(text in p for p in self.state(where)["prompts"]), seconds)

    def vendor_requests(self, where="cluster"):
        return [r for r in self.state(where)["requests"] if "/sessions" in r[2]]

    def pods(self):
        pods = json.loads(self.kubectl("-n", AGENTS, "get", "pods", "-o", "json"))["items"]
        return [p["metadata"]["name"] for p in pods if not p["metadata"].get("deletionTimestamp")
                and p["status"].get("phase") == "Running"]

    def pod(self):
        if not until(lambda: len(self.pods()) == 1, 120):
            raise RuntimeError("expected one sandbox Pod: %s" % self.pods())
        return self.pods()[0]

    def probe(self):
        return json.loads(self.kubectl("-n", AGENTS, "exec", self.pod(), "-c", "agent", "--", "python3", "-c", PROBE))

    def refused(self, name, reads=403):
        """The gateway refuses the routes, and the vendor never sees them."""
        before = self.vendor_requests()
        found = self.probe()
        wanted = [reads, 403, 403, 403]
        self.check(name + ": the gateway refuses the routes", list(found.values()) == wanted, found)
        self.check(name + ": the vendor saw none of them", self.vendor_requests() == before)

    def session(self):
        """The newest session of the cluster."""
        rows = json.loads(self.sproozi("ls", "--cluster", "--json").stdout)["sessions"]
        return next(r["id"] for r in rows if r["phase"] == "active")

    def status(self, session, *args):
        return json.loads(self.sproozi("status", session, *args, "--json").stdout)

    def terminal(self, name, *args):
        return Terminal(self, name, [str(self.work / "sproozi"), *args])

    def offer(self):
        """What the cluster's administrator does to offer remote control."""
        stored = json.loads(self.kubectl("-n", SESSIONS, "get", "configmap", "sproozi-work-profile", "-o", "json"))
        profile = json.loads(stored["data"]["profile.json"])
        profile["remoteControl"] = True
        stored["data"]["profile.json"] = json.dumps(profile, indent=2)
        stored["metadata"] = {"name": "sproozi-work-profile", "namespace": SESSIONS}
        self.kubectl("-n", SESSIONS, "delete", "configmap", "sproozi-work-profile")
        self.kubectl("create", "-f", "-", given=json.dumps(stored))
        self.kubectl("-n", SESSIONS, "rollout", "restart", "deployment/sproozi-work")
        self.kubectl("-n", SESSIONS, "rollout", "status", "deployment/sproozi-work", "--timeout=600s")

    # The steps.

    def up(self):
        certificate = self.out / "local-vendor"
        certificate.mkdir(exist_ok=True)
        subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
                        "-keyout", str(certificate / "key.pem"), "-out", str(certificate / "ca.pem"), "-days", "2", "-subj",
                        "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1"], check=True, capture_output=True)
        for name in ("ca.pem", "key.pem"):
            (certificate / name).chmod(0o600)
        self.env.update(SPROOZI_TRY_OFFER="0", SPROOZI_TRY_PROVIDER_URL="https://127.0.0.1:%d" % PORT,
                        SPROOZI_TRY_PROVIDER_CA=str(certificate / "ca.pem"))
        for where in ("cluster", "docker"):
            subprocess.run([str(TRY), "up", where], env=self.env, check=True, stdin=subprocess.DEVNULL)

    def serve(self):
        certificate = self.out / "local-vendor"
        self.vendor = subprocess.Popen([sys.executable, str(HERE / "vendor.py"), "127.0.0.1", str(PORT),
                                        str(certificate / "ca.pem"), str(certificate / "key.pem")],
                                       stderr=(self.out / "local-vendor.log").open("a"))

    def not_offered(self):
        r = self.sproozi("run", *CLUSTER, "--remote")
        self.check("not offered: run --cluster --remote refuses with the reason",
                   r.returncode == 1 and "this cluster doesn't offer remote control" in r.stderr and LINK not in r.stdout, r.stderr)
        session = self.session()
        r = self.sproozi("remote", session[:8], "--cluster")
        self.check("not offered: remote ID refuses with the reason",
                   r.returncode == 1 and "this cluster doesn't offer remote control" in r.stderr, r.stderr)
        self.refused("not offered")
        self.check("not offered: the vendor has no remote session", self.state()["titles"] == [], self.state()["titles"])
        self.offer()
        r = self.sproozi("remote", session[:8], "--cluster")
        self.check("offered later: a session started before says to stop and resume it",
                   r.returncode == 1 and "started without remote control" in r.stderr, r.stderr)
        self.check("cancel it", self.sproozi("cancel", session, "--cluster").returncode == 0)

    def offered(self):
        began = time.monotonic()
        r = self.sproozi("run", *CLUSTER, "--remote")
        self.check("offered: run --cluster --remote prints the link and returns", r.returncode == 0 and LINK in r.stdout, r.stderr)
        print("     took %.0f s" % (time.monotonic() - began))
        session, pod = self.session(), self.pod()
        self.check("the vendor shows the repository and session", self.state()["titles"] == ["sproozi " + session[:8]],
                   self.state()["titles"])
        self.check("switching on sent no prompt", self.state()["prompts"] == [], self.state()["prompts"])
        self.phone("PHONE-ONE RUN-HOSTNAME")
        self.check("a phone prompt runs in the Pod with nobody attached",
                   until(lambda: any(pod in h for h in self.state()["hostnames"])), (pod, self.state()["hostnames"]))

        t = self.terminal("attach", "attach", session[:8], "--cluster")
        self.check("attach shows the phone's turn", t.wait("PHONE-ONE", 60), t.text()[-1500:])
        t.type("TYPED-HERE")
        t.type("\r")
        self.check("a prompt typed here runs too", self.prompted("TYPED-HERE"), self.state()["prompts"])
        time.sleep(2)
        t.type("half a prompt")
        self.check("detach", t.detach() == 0, t.text()[-500:])
        self.check("the stream stays open after detaching", until(lambda: self.state()["streams"] == 1), self.state()["streams"])

        t = self.terminal("qr", "remote", session[:8], "--cluster")
        self.check("remote ID in a terminal shows a QR code", t.end() == 0 and t.raw.count(b"\x1b[30;107m") > 100
                   and LINK.encode() in t.raw, t.text()[-1500:])

        r = self.sproozi("remote", session[:8], "--off", "--cluster")
        self.check("--off", r.returncode == 0, r.stderr)
        self.check("--off cuts the stream", until(lambda: self.state()["streams"] == 0, 5), self.state()["streams"])
        self.refused("off", reads=200)
        before = self.vendor_requests()
        time.sleep(40)  # longer than the client's heartbeat
        self.check("off: the client's own requests don't arrive either", self.vendor_requests() == before,
                   self.vendor_requests()[len(before):])

        r = self.sproozi("remote", session[:8], "--cluster")
        self.check("remote ID switches it on again", r.returncode == 0 and LINK in r.stdout, r.stderr)
        self.check("the same Pod runs", self.pod() == pod)
        self.check("the half prompt was never sent", not self.prompted("half a prompt", seconds=1))
        t = self.terminal("draft", "attach", session[:8], "--cluster")
        self.check("and is still in the terminal", t.wait("half a prompt", 30), t.text()[-1500:])
        t.type("\x15")
        t.detach()

        self.phone("SLOW-PHONE")
        self.check("a long phone prompt starts", self.prompted("SLOW-PHONE"))
        result = {}
        stopping = threading.Thread(target=lambda: result.update(r=self.sproozi("stop", session, "--cluster", "--json")))
        stopping.start()
        self.check("stop cuts the stream at once", until(lambda: self.state()["streams"] == 0, 20), self.state()["streams"])
        self.check("and waits for the phone's turn", stopping.is_alive())
        self.phone("TOO-LATE")
        self.lab("cluster", "release", "")
        stopping.join(300)
        self.check("the stop succeeds", result.get("r") is not None and result["r"].returncode == 0, result)
        stopped = self.settled(session, "--cluster")
        self.check("and keeps the conversation", stopped["phase"] == "retained" and bool(stopped.get("threadId")), stopped)
        self.check("a prompt after the stop never ran", not self.prompted("TOO-LATE", seconds=1))

        r = self.sproozi("resume", session, "--cluster", "-d")
        self.check("resume", r.returncode == 0, r.stderr)
        self.pod()
        self.until_probe()
        titles = len(self.state()["titles"])
        self.refused("resumed", reads=200)
        self.check("resume starts off", self.state()["streams"] == 0 and len(self.state()["titles"]) == titles)
        self.check("stop it", self.sproozi("stop", session, "--cluster").returncode == 0)
        self.settled(session, "--cluster")
        r = self.sproozi("resume", session, "--cluster", "--remote")
        self.check("resume --remote turns it on", r.returncode == 0 and LINK in r.stdout, r.stderr)
        pod = self.pod()
        seen = len(self.state()["hostnames"])
        self.phone("PHONE-RESUMED RUN-HOSTNAME")
        self.check("a phone prompt runs in the resumed Pod",
                   until(lambda: any(pod in h for h in self.state()["hostnames"][seen:])), (pod, self.state()["hostnames"]))
        self.check("cancel it", self.sproozi("cancel", session, "--cluster").returncode == 0)

    def until_probe(self):
        """Waits for Claude Code to run in the sandbox."""
        def running():
            try:
                return bool(self.probe())
            except RuntimeError:
                return False
        self.check("Claude Code runs again", until(running, 90))

    def settled(self, session, *args):
        view = {}
        until(lambda: view.update(self.status(session, *args)) or view["phase"] not in ("active", "stopping"), 240)
        return view

    def deadline(self):
        r = self.sproozi("run", *CLUSTER, "--remote", "--max-duration", "100s")
        ends = time.monotonic() + 100
        self.check("deadline: run --remote --max-duration", r.returncode == 0 and LINK in r.stdout, r.stderr)
        session = self.session()
        self.phone("PHONE-DEADLINE RUN-HOSTNAME")
        self.check("deadline: a phone prompt runs before it", self.prompted("PHONE-DEADLINE", seconds=40))
        self.check("deadline: the stream is open", self.state()["streams"] == 1, self.state()["streams"])
        time.sleep(max(0, ends - time.monotonic()))
        self.check("deadline: the stream ends with it", until(lambda: self.state()["streams"] == 0, 20), self.state()["streams"])
        view = self.settled(session, "--cluster")
        self.check("deadline: the session ends and keeps its work", view["phase"] == "retained", view)
        r = self.sproozi("remote", session, "--cluster")
        self.check("deadline: remote ID says that it isn't running", r.returncode == 1 and LINK not in r.stdout, r.stderr)
        before = self.vendor_requests()
        time.sleep(10)
        self.check("deadline: nothing more arrives", self.vendor_requests() == before)
        r = self.sproozi("resume", session, "--cluster", "--remote", "--max-duration", "10m")
        self.check("deadline: resume --remote continues it", r.returncode == 0 and LINK in r.stdout, r.stderr)
        self.check("cancel it", self.sproozi("cancel", session, "--cluster").returncode == 0)

    def sign_in_locally(self):
        """One session without a sign-in, then the invented one in its volume."""
        r = self.sproozi("run", "--harness", "claude-code", "--remote")
        self.check("Docker: run --remote before a sign-in says what to do",
                   r.returncode == 1 and "isn't signed in" in r.stderr and "/login" in r.stderr, r.stderr)
        for s in json.loads(self.sproozi("ls", "--json").stdout)["sessions"]:
            self.sproozi("cancel", s["id"])
        wrapper = (self.work / "sproozi").read_text()
        docker = {**os.environ, **dict(re.findall(r"(DOCKER_[A-Z]+)='([^']*)'", wrapper))}
        installation = re.search(r"sproozi-([0-9a-f]{8})\b", (self.work / "root/installation.json").read_text())[1]
        volumes = subprocess.check_output(["docker", "volume", "ls", "-q", "--filter", "name=sproozi-%s" % installation],
                                          env=docker, text=True).split()
        login = subprocess.check_output([sys.executable, str(RENDER), "--login"])
        subprocess.run(["docker", "run", "--rm", "-i", "--network", "none", "--user", "0:0", "-v", volumes[0] + ":/login",
                        "--entrypoint", "/bin/sh", "docker.io/sproozi-session/native:sproozi-" + self.env["SPROOZI_TRY_NAME"], "-c",
                        "cat > /login/.credentials.json && chmod 600 /login/.credentials.json && "
                        "chown 1000:1000 /login/.credentials.json"], input=login, check=True, env=docker, capture_output=True)

    def bound_locally(self):
        """Gives local sessions the cluster's allowance: it takes none without."""
        file = self.work / "root/config.json"
        config = json.loads(file.read_text())
        config["allowances"]["model.inference"]["units"] = {"bounded": True, "value": UNITS}
        file.write_text(json.dumps(config, indent=2))
        for action in ("stop", "start"):
            r = self.sproozi("service", action)
            self.check("Docker: service " + action, r.returncode == 0, r.stderr)

    def move(self):
        self.bound_locally()
        self.sign_in_locally()
        r = self.sproozi("run", "--harness", "claude-code", "--remote", "--max-duration", "1h")
        self.check("Docker: run --remote", r.returncode == 0 and LINK in r.stdout, r.stderr)
        session = next(s["id"] for s in json.loads(self.sproozi("ls", "--json").stdout)["sessions"] if s["phase"] == "active")
        self.phone("PHONE-LOCAL", "docker")
        self.check("Docker: a phone prompt runs", self.prompted("PHONE-LOCAL", "docker"), self.state("docker")["prompts"])
        self.check("Docker: the stream is open", until(lambda: self.state("docker")["streams"] == 1))
        time.sleep(2)

        titles = len(self.state()["titles"])
        r = self.sproozi("move", session, "--cluster")
        self.check("move to the cluster", r.returncode == 0, r.stderr)
        self.check("move: the local stream is cut", until(lambda: self.state("docker")["streams"] == 0, 5))
        self.until_probe()
        self.refused("moved to the cluster", reads=200)
        self.check("moved to the cluster: starts off", self.state()["streams"] == 0 and len(self.state()["titles"]) == titles)
        r = self.sproozi("remote", session[:8])
        self.check("moved to the cluster: remote ID turns it on", r.returncode == 0 and LINK in r.stdout, r.stderr)
        pod, seen = self.pod(), len(self.state()["hostnames"])
        self.phone("PHONE-MOVED RUN-HOSTNAME")
        self.check("moved to the cluster: a phone prompt runs in the Pod",
                   until(lambda: any(pod in h for h in self.state()["hostnames"][seen:])), (pod, self.state()["hostnames"]))
        time.sleep(2)

        local = len(self.state("docker")["titles"])
        r = self.sproozi("move", session, "--local")
        self.check("move back to Docker", r.returncode == 0, r.stderr)
        self.check("move back: the cluster's stream is cut", until(lambda: self.state()["streams"] == 0, 5))
        time.sleep(15)
        self.check("moved back: starts off", self.state("docker")["streams"] == 0 and len(self.state("docker")["titles"]) == local)
        r = self.sproozi("remote")
        self.check("moved back: remote turns it on", r.returncode == 0 and LINK in r.stdout, r.stderr)
        self.phone("PHONE-BACK", "docker")
        self.check("moved back: a phone prompt runs", self.prompted("PHONE-BACK", "docker"))
        self.check("cancel it", self.sproozi("cancel", session).returncode == 0)

    def audit(self):
        log = self.kubectl("-n", "sproozi-system", "logs", "deployment/sproozi-gateway", "--tail=-1")
        records = [line for line in log.splitlines() if '"remote-control"' in line]
        (self.out / "gateway-remote-control.jsonl").write_text("\n".join(records) + "\n")
        self.check("the gateway recorded the requests", len(records) > 10, len(records))
        self.check("without credentials, prompts or queries",
                   not any(s in "\n".join(records) for s in ("sk-ant", "eyJ", "PHONE", "?")), records[:3])
        for where in ("cluster", "docker"):
            self.check("only the sign-in reached the %s vendor" % where, self.state(where)["wrongCredential"] == 0)

    def logs(self):
        for namespace, name in (("sproozi-system", "sproozi-gateway"), ("sproozi-system", "sproozi-controller-manager"),
                                (SESSIONS, "sproozi-work")):
            (self.out / (name + ".log")).write_text(self.kubectl("-n", namespace, "logs", "deployment/" + name, "--tail=-1", check=False))
        service = self.work / "root/logs/service.log"
        if service.exists():
            (self.out / "local-service.log").write_text(service.read_text(errors="replace"))

    def down(self):
        r = subprocess.run([str(TRY), "down"], env=self.env, stdin=subprocess.DEVNULL, capture_output=True, text=True)
        print(r.stdout + r.stderr, flush=True)
        self.check("try.sh down", r.returncode == 0 and not self.work.exists(), r.stderr)


class Terminal:
    """A person's terminal around one command."""
    PROBES = {b"\x1b[6n": b"\x1b[1;1R", b"\x1b[c": b"\x1b[?1;2c", b"\x1b[?u": b"\x1b[?0u"}

    def __init__(self, lab, name, command):
        self.file, self.raw, self.code = lab.out / ("terminal-%s.txt" % name), b"", None
        self.pid, self.fd = pty.fork()
        if self.pid == 0:
            os.environ["TERM"] = "xterm-256color"
            os.execv(command[0], command)
        fcntl.ioctl(self.fd, termios.TIOCSWINSZ, struct.pack("HHHH", 45, 160, 0, 0))

    def pump(self, seconds):
        end = time.monotonic() + seconds
        while self.code is None and time.monotonic() < end:
            if not select.select([self.fd], [], [], 0.1)[0]:
                continue
            try:
                data = os.read(self.fd, 65536)
            except OSError:
                data = b""
            if not data:
                self.code = os.waitstatus_to_exitcode(os.waitpid(self.pid, 0)[1])
                break
            self.raw += data
            for question, answer in self.PROBES.items():
                for _ in range(data.count(question)):
                    os.write(self.fd, answer)
        self.file.write_text(self.text())

    def text(self):
        text = re.sub(r"\x1b\][^\x07\x1b]*(\x07|\x1b\\)", "", self.raw.decode(errors="replace"))
        text = re.sub(r"\x1b\[(\d*)C", lambda m: " " * int(m[1] or 1), text)
        return re.sub(r"\n\s*\n+", "\n", re.sub(r"\x1b\[[0-9;?<>=]*[ -/]*[@-~]", "\n", text))

    def wait(self, text, seconds):
        """Waits for text, however the client spaced it."""
        end = time.monotonic() + seconds
        while time.monotonic() < end and self.code is None:
            if re.sub(r"\s", "", text) in re.sub(r"\s", "", self.text()):
                return True
            self.pump(0.5)
        return re.sub(r"\s", "", text) in re.sub(r"\s", "", self.text())

    def type(self, keys):
        os.write(self.fd, keys.encode())
        self.pump(1)

    def detach(self):
        os.write(self.fd, b"\x1d")
        return self.end(20)

    def end(self, seconds=90):
        self.pump(seconds)
        return self.code


def until(what, seconds=60):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        if what():
            return True
        time.sleep(0.5)
    return False


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("work", type=Path)
    parser.add_argument("evidence", type=Path)
    parser.add_argument("--keep", action="store_true", help="leave the cluster and installation running")
    parser.add_argument("--only", nargs="*", help="run these steps against what a --keep run left")
    args = parser.parse_args()
    lab = Lab(args.work.resolve(), args.evidence.resolve())
    steps = ["up", "not_offered", "offered", "deadline", "move", "audit"] if args.only is None else args.only
    try:
        for name in steps:
            if name != "up" and lab.vendor is None:
                lab.serve()
            print("== " + name, flush=True)
            getattr(lab, name)()
    except Exception as error:
        lab.check("no step broke", False, repr(error))
    finally:
        if lab.work.exists():
            lab.logs()
        if not args.keep:
            lab.down()
        if lab.vendor:
            lab.vendor.terminate()
    print("FAILED: " + "; ".join(lab.failures) if lab.failures else "ALL PASSED")
    sys.exit(bool(lab.failures))


if __name__ == "__main__":
    main()
