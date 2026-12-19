#!/usr/bin/env python3
"""Rehearse the README's steps up to the sign-in, as a person would in a
terminal, with the real Anthropic address and no sign-in.

usage: signin.py WORK_DIRECTORY EVIDENCE_DIRECTORY docker|cluster
"""
from pathlib import Path
import subprocess
import sys

from prove import Lab

COMMANDS = {"docker": ["run", "--harness", "claude-code", "--remote"],
            "cluster": ["run", "--cluster", "--repository", "sproozi", "--harness", "claude-code", "--remote"]}


def main():
    work, out, where = Path(sys.argv[1]).resolve(), Path(sys.argv[2]).resolve(), sys.argv[3]
    lab = Lab(work, out)
    t = lab.terminal("signin-" + where, *COMMANDS[where])
    lab.check("the command opens Claude Code to sign in", t.wait("isn't signed in", 240) and t.wait("bypass permissions on", 120),
              t.text()[-2000:])
    t.type("/login")
    t.type("\r")
    lab.check("it offers the sign-in", t.wait("Select login method", 60), t.text()[-2000:])
    t.type("\r")
    lab.check("it shows the link and waits for the code", t.wait("Paste code here", 60), t.text()[-2000:])
    code = t.detach()
    lab.check("Ctrl-] leaves and says what is missing", code == 1 and t.wait("remote control isn't on yet", 1), (code, t.text()[-1500:]))
    subprocess.run([str(work / "sproozi"), "ls"] + (["--cluster"] if where == "cluster" else []), check=False)
    print("FAILED: " + "; ".join(lab.failures) if lab.failures else "ALL PASSED")
    sys.exit(bool(lab.failures))


if __name__ == "__main__":
    main()
