#!/usr/bin/env python3
"""A stand-in for Claude's API and remote-control service. No real account.

usage: vendor.py ADDRESS PORT CERTIFICATE KEY

/lab/state, /lab/phone and /lab/release let prove.py read what it saw, send a
prompt as a phone would, and end a turn whose prompt holds SLOW.
/lab/profile-delay sets the seconds that the account's profile takes. A prompt that
holds RUN-HOSTNAME makes the model run hostname and records what it printed.
"""
import json, queue, ssl, sys, threading, time, uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

ADDRESS, PORT, CERT, KEY = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4]
TOKEN = "sk-ant-oat01-lab-fixture"
SESSION = "0123456789abcdefghijABCD"
LOCK = threading.Lock()
STATE = {"requests": [], "prompts": [], "titles": [], "streams": 0, "wrongCredential": 0, "hostnames": [], "profileDelay": 0}
EVENTS, RELEASE = queue.Queue(), threading.Event()


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_):
        pass

    def answer(self, code, value):
        data = json.dumps(value).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def handle_any(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        path = self.path.split("?")[0]
        if path == "/lab/state":
            with LOCK:
                return self.answer(200, STATE)
        if path == "/lab/phone":
            if b"SLOW" in body:
                RELEASE.clear()
            EVENTS.put(body.decode())
            return self.answer(200, {})
        if path == "/lab/release":
            RELEASE.set()
            return self.answer(200, {})
        if path == "/lab/profile-delay":
            STATE["profileDelay"] = float(body)
            return self.answer(200, {})
        credential = self.headers.get("Authorization", "")
        with LOCK:
            STATE["requests"].append([round(time.time(), 1), self.command, path])
            if credential not in ("Bearer " + TOKEN, "Bearer eyJGSVhUVVJF.eyJzdWIiOiJmaXh0dXJlIn0.sig"):
                STATE["wrongCredential"] += 1
        account, org = "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
        if path == "/v1/messages":
            return self.model(json.loads(body))
        if path == "/api/oauth/profile":
            time.sleep(STATE["profileDelay"])
            return self.answer(200, {"account": {"uuid": account, "email": "fixture@example.invalid", "full_name": "Fixture",
                "display_name": "Fixture", "has_claude_max": True, "created_at": "2025-01-01T00:00:00Z"},
                "organization": {"uuid": org, "name": "Fixture", "organization_type": "claude_max",
                "rate_limit_tier": "default_claude_max_5x", "billing_type": "stripe_subscription",
                "subscription_status": "active", "subscription_created_at": "2025-01-01T00:00:00Z"}})
        if path == "/api/oauth/claude_cli/roles":
            return self.answer(200, {"organization_role": "admin", "organization_name": "Fixture"})
        if path == "/v1/code/sessions":
            with LOCK:
                STATE["titles"].append(json.loads(body).get("title"))
            return self.answer(200, {"session": {"id": "cse_" + SESSION, "status": "active"}})
        if path.endswith("/bridge"):
            return self.answer(200, {"worker_jwt": "eyJGSVhUVVJF.eyJzdWIiOiJmaXh0dXJlIn0.sig", "expires_in": 3600,
                                     "api_base_url": "https://api.anthropic.com", "worker_epoch": "1"})
        if path.endswith("/worker/events/stream"):
            return self.stream()
        if path.startswith(("/v1/code/sessions/", "/v1/sessions/")):
            return self.answer(200, {"ok": True, "worker": {"external_metadata": {}}, "data": [],
                                     "session": {"id": "cse_" + SESSION, "status": "active"}})
        return self.answer(404, {"error": {"type": "not_found_error", "message": "fixture"}})

    do_GET = do_POST = do_PUT = handle_any

    def event_stream(self):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Connection", "close")
        self.end_headers()
        self.close_connection = True

    def stream(self):
        self.event_stream()
        with LOCK:
            STATE["streams"] += 1
        try:
            while True:
                try:
                    text = EVENTS.get(timeout=0.5)
                except queue.Empty:
                    self.wfile.write(b":keepalive\n\n")
                    self.wfile.flush()
                    continue
                name = str(uuid.uuid4())
                data = {"event_id": name, "event_type": "user", "sequence_num": time.time_ns(), "source": "client",
                        "client_platform": "ios", "created_at": "2026-12-19T00:00:00Z",
                        "payload": {"type": "user", "uuid": name, "session_id": "cse_" + SESSION, "client_platform": "ios",
                                    "parent_tool_use_id": None, "message": {"role": "user", "content": text}}}
                self.wfile.write(("event: client_event\nid: 1\ndata: " + json.dumps(data) + "\n\n").encode())
                self.wfile.flush()
        except OSError:
            pass
        finally:
            with LOCK:
                STATE["streams"] -= 1

    def model(self, q):
        block, delta, reason = {"type": "text", "text": ""}, {"type": "text_delta", "text": "lab answer"}, "end_turn"
        if q.get("tools"):
            last = [m for m in q["messages"] if m["role"] == "user"][-1]
            with LOCK:
                STATE["prompts"].append(json.dumps(last))
            if "SLOW" in json.dumps(last):
                RELEASE.wait(300)
            results = [p for p in last["content"] if isinstance(p, dict) and p.get("type") == "tool_result"]
            if results:
                with LOCK:
                    STATE["hostnames"].append(json.dumps(results[-1].get("content")))
            elif "RUN-HOSTNAME" in json.dumps(last):
                block = {"type": "tool_use", "id": "toolu_" + uuid.uuid4().hex[:20], "name": "Bash", "input": {}}
                delta = {"type": "input_json_delta",
                         "partial_json": json.dumps({"command": "hostname", "description": "Print the hostname"})}
                reason = "tool_use"
        self.event_stream()

        def event(kind, **fields):
            self.wfile.write(("event: %s\ndata: %s\n\n" % (kind, json.dumps({"type": kind, **fields}))).encode())
            self.wfile.flush()
        event("message_start", message={"id": "msg_" + uuid.uuid4().hex[:20], "type": "message", "role": "assistant",
              "model": q["model"], "content": [], "stop_reason": None, "stop_sequence": None,
              "usage": {"input_tokens": 10, "output_tokens": 1, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0}})
        event("content_block_start", index=0, content_block=block)
        event("content_block_delta", index=0, delta=delta)
        event("content_block_stop", index=0)
        event("message_delta", delta={"stop_reason": reason, "stop_sequence": None}, usage={"output_tokens": 3})
        event("message_stop")


server = ThreadingHTTPServer((ADDRESS, PORT), Handler)
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(CERT, KEY)
server.socket = context.wrap_socket(server.socket, server_side=True, do_handshake_on_connect=False)
server.serve_forever()
