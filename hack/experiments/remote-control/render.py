#!/usr/bin/env python3
"""Render the cluster objects for try.sh.

They are the Claude executor proof's objects (hack/verify/claude-remote-kind),
with remoteControl set when --offer is given, longer limits, and either the
real Anthropic upstream with no stored sign-in or, with --lab, the fake vendor
in lab/vendor.py with an invented one.
"""
import argparse
import importlib.util
import json
from pathlib import Path
import sys

import yaml

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[2]
spec = importlib.util.spec_from_file_location("proof_render", ROOT / "hack/verify/claude-remote-kind/render.py")
R = importlib.util.module_from_spec(spec)
spec.loader.exec_module(R)
UNITS = 5_000_000
LAB_TOKEN = "sk-ant-oat01-lab-fixture"


def lab_login():
    """The invented sign-in that lab/vendor.py accepts."""
    return json.dumps({"claudeAiOauth": {
        "accessToken": LAB_TOKEN, "refreshToken": "sk-ant-ort01-lab-fixture", "expiresAt": 4102444800000,
        "scopes": ["user:inference", "user:profile", "user:sessions:claude_code", "user:mcp_servers", "user:file_upload"],
        "subscriptionType": "max"}})


def instructions():
    documents = yaml.safe_load_all((R.EXAMPLE / "runtime.yaml").read_text())
    return next(d for d in documents if d["kind"] == "AgentTemplate")["spec"]["instructions"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--control-image")
    parser.add_argument("--native-image")
    parser.add_argument("--ca-file", type=Path)
    parser.add_argument("--offer", action="store_true", help="let people switch on remote control")
    parser.add_argument("--lab", action="store_true")
    parser.add_argument("--instructions", action="store_true", help="print the approved instructions and stop")
    parser.add_argument("--login", action="store_true", help="print the invented sign-in and stop")
    args = parser.parse_args()
    if args.instructions or args.login:
        sys.stdout.write(instructions() if args.instructions else lab_login())
        return
    documents, profile = R.render(args.control_image, args.native_image, args.ca_file.read_text(), "sign-in", "8h")
    profile["allowances"]["model.inference"]["units"]["value"] = UNITS
    # A local installation's default, so that a session can move both ways.
    profile["maxCheckpointBytes"] = 32 << 20
    if args.offer:
        profile["remoteControl"] = True
    kept = []
    for doc in documents:
        kind, meta = doc["kind"], doc["metadata"]
        fixture = meta.get("namespace") == R.FIXTURE or kind == "Namespace" and meta["name"] == R.FIXTURE
        login = kind == "Pod" or kind == "PersistentVolumeClaim" and meta["name"] == R.LOGIN_CLAIM
        if (fixture or login) and not args.lab:
            continue
        if kind == "AgentPolicy":
            doc["spec"]["budgets"]["model.inference"]["maxUnits"] = UNITS
        if meta["name"] == "sproozi-work-profile":
            doc["data"]["profile.json"] = json.dumps(profile, indent=2)
        if meta["name"] == "claude-fixture-code":
            doc["data"]["provider.py"] = (HERE / "lab/vendor.py").read_text()
        if kind == "Deployment" and meta["name"] == "claude-fixture":
            doc["spec"]["template"]["spec"]["containers"][0]["command"] += ["0.0.0.0", "8443", "/tls/tls.crt", "/tls/tls.key"]
        if kind == "Pod":
            doc["spec"]["containers"][0]["env"][0]["value"] = lab_login()
        if kind == "Deployment" and meta["name"] == "sproozi-gateway" and not args.lab:
            # The public upstream, trusted through the image's own CAs.
            container = doc["spec"]["template"]["spec"]["containers"][0]
            container["env"] = [e for e in container["env"] if e["name"] not in ("ANTHROPIC_UPSTREAM_URL", "SSL_CERT_FILE")]
        kept.append(doc)
    sys.stdout.write(yaml.safe_dump_all(kept, sort_keys=False))


if __name__ == "__main__":
    main()
