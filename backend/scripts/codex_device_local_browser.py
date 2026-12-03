"""Exercise a disposable localhost relay, local SMTP sink, and a built portal.

Usage: python3 scripts/codex_device_local_browser.py DIST TLS_CERT TLS_KEY
Relay must listen on 127.0.0.1:55480, use https://localhost:55481 as frontend_url,
and send mail via 127.0.0.1:55425. The fixture owns a public active group 9 named
特惠010, enables verified email registration, and never uses external services.
For model forwarding set CODEX_QA_LOCAL_UPSTREAM=1 and assign group 9 one
OpenAI key account pointing at http://127.0.0.1:55482/v1 with the fixture key
fixture-local-only. Enable test balance for newly registered local accounts.
"""

import email
import html
import http.client
import json
import mimetypes
import os
import queue
import re
import secrets
import socketserver
import ssl
import sys
import threading
import urllib.error
import urllib.parse
import urllib.request
from email import policy
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from playwright.sync_api import sync_playwright

API = "http://127.0.0.1:55480"
SITE = "https://localhost:55481"
MAIL = queue.Queue()
UPSTREAM = queue.Queue()


class Upstream(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        assert self.path == "/v1/responses" and self.headers["Authorization"] == "Bearer fixture-local-only"
        UPSTREAM.put(body["model"])
        out = json.dumps({"id":"resp_fixture","object":"response","model":body["model"],"status":"completed",
                          "output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture-ok"}]}],
                          "usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}).encode()
        self.send_response(200)
        self.send_header("Content-Type","application/json")
        self.send_header("Content-Length",str(len(out)))
        self.end_headers()
        self.wfile.write(out)


def probe(key):
    headers = {"Authorization":"Bearer " + key, "Content-Type":"application/json"}
    with urllib.request.urlopen(urllib.request.Request(API + "/v1/models",headers=headers)) as res:
        assert json.load(res)["data"]
    body = json.dumps({"model":"gpt-5.4","input":"fixture","stream":False}).encode()
    req = urllib.request.Request(API + "/v1/responses", data=body, headers=headers)
    try:
        with urllib.request.urlopen(req) as res:
            assert json.load(res)["id"] == "resp_fixture"
    except urllib.error.HTTPError as err:
        raise AssertionError(f"Local /v1/responses returned {err.code}") from None
    assert UPSTREAM.get(timeout=2) == "gpt-5.4"
    print("PASS group-9 key authenticates models and a non-streaming Responses request to local upstream")


class Sink(socketserver.StreamRequestHandler):
    def handle(self):
        self.wfile.write(b"220 localhost fixture\r\n")
        while line := self.rfile.readline():
            cmd = line.split(b" ", 1)[0].strip().upper()
            if cmd == b"EHLO":
                self.wfile.write(b"250-localhost\r\n250 AUTH PLAIN\r\n")
            elif cmd == b"AUTH":
                self.wfile.write(b"235 ok\r\n")
            elif cmd == b"DATA":
                self.wfile.write(b"354 continue\r\n")
                raw = bytearray()
                while (chunk := self.rfile.readline()) not in (b".\r\n", b""):
                    raw.extend(chunk)
                MAIL.put(email.message_from_bytes(raw, policy=policy.default))
                self.wfile.write(b"250 accepted\r\n")
            elif cmd == b"QUIT":
                self.wfile.write(b"221 goodbye\r\n")
                return
            else:
                self.wfile.write(b"250 ok\r\n")


class Portal(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_GET(self):
        self.serve()

    def do_POST(self):
        self.serve()

    def serve(self):
        if self.path.startswith(("/api/", "/v1/")):
            upstream = http.client.HTTPConnection("127.0.0.1", 55480, timeout=15)
            try:
                headers = {key: val for key, val in self.headers.items()
                           if key.lower() in ("authorization", "content-type", "accept-language")}
                body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
                upstream.request(self.command, self.path, body=body, headers=headers)
                res = upstream.getresponse()
                self.send_response(res.status)
                self.send_header("Content-Type", res.getheader("Content-Type", "application/json"))
                out = res.read()
            finally:
                upstream.close()
        else:
            path = self.server.dist / urllib.parse.urlsplit(self.path).path.lstrip("/")
            if not path.resolve().is_relative_to(self.server.dist):
                self.send_error(404)
                return
            if not path.is_file():
                path = self.server.dist / "index.html"
            out = path.read_bytes()
            self.send_response(200)
            self.send_header("Content-Type", mimetypes.guess_type(path)[0] or "application/octet-stream")
        self.send_header("Content-Length", str(len(out)))
        self.end_headers()
        self.wfile.write(out)


def post(suffix, data):
    req = urllib.request.Request(API + "/api/v1/" + suffix,
                                 data=json.dumps(data).encode(),
                                 headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req) as res:
            return json.load(res)["data"]
    except urllib.error.HTTPError as err:
        raise AssertionError(f"{suffix} returned {err.code}") from None


def run(page, context):
    email_address = "codex" + secrets.token_hex(6) + "@example.test"
    password = secrets.token_hex(20)
    d = post("auth/codex-device/start", {})
    device = {"device_code": d["device_code"]}
    poll = lambda: post("auth/codex-device/token", device)
    assert poll() == {"status": "pending"}
    page.goto(SITE + "/codex/connect?intent=register#" + d["user_code"])
    page.wait_for_url(lambda url: urllib.parse.urlsplit(url).path == "/register")
    assert urllib.parse.parse_qs(urllib.parse.urlsplit(page.url).query) == {"redirect": ["/codex/connect"]}
    page.locator("#email").fill(email_address)
    page.locator("#password").fill(password)
    page.locator("#confirmPassword").fill(password)
    with page.expect_response(lambda res: res.url.endswith("/auth/send-verify-code")) as sent:
        page.locator('form button[type="submit"]').click()
    verify_response = sent.value
    assert verify_response.ok, (verify_response.status, verify_response.json().get("reason"))
    page.locator("#code").wait_for()
    message = MAIL.get(timeout=15)
    assert message["To"].addresses[0].addr_spec == email_address
    body = message.get_body(preferencelist=("html",)).get_content()
    href = html.unescape(re.search(r'href="([^"]+)"', body).group(1))
    assert href.startswith(SITE + "/codex/verify#")
    verification = context.new_page()
    verification.goto(href)
    assert page.locator("#code").input_value() == ""
    assert poll() == {"status": "pending"}
    verification.locator("section button").first.click()
    page.wait_for_function("document.querySelector('#code')?.value.length === 6")
    assert poll() == {"status": "pending"}
    page.locator('form button[type="submit"]').click()
    page.wait_for_url("**/codex/connect")
    assert poll() == {"status": "pending"}
    assert page.get_by_text(email_address, exact=False).count()
    form = page.locator("section form")
    assert form.locator("button").is_disabled()
    form.locator("input").fill(d["user_code"][-4:])
    form.locator("button").click()
    page.locator('section [role="status"]').wait_for()
    key = poll()
    assert key["group_id"] == 9 and key["api_key"] and key == poll()
    for _ in range(2):
        assert post("auth/codex-device/ack", device) == {"status": "active"}
    if os.getenv("CODEX_QA_LOCAL_UPSTREAM") == "1":
        probe(key["api_key"])
    print("PASS new account: email link, explicit same-browser transfer, registration, consent, repeat delivery and acknowledgement")
    fresh = post("auth/codex-device/start", {})
    page = context.new_page()
    page.goto(SITE + "/codex/connect?intent=login#" + fresh["user_code"])
    form = page.locator("section form")
    form.locator("input").fill(fresh["user_code"][-4:])
    form.locator("button").click()
    page.locator('section [role="status"]').wait_for()
    second = {"device_code": fresh["device_code"]}
    other_key = post("auth/codex-device/token", second)
    assert other_key["api_key"] != key["api_key"]
    assert post("auth/codex-device/ack", second) == {"status":"active"}
    print("PASS existing account: independent device authorization and distinct group-9 key")
    signed_out = context.browser.new_context(ignore_https_errors=True, locale="en-US")
    signed_out.route("**/*", lambda r: r.continue_() if urllib.parse.urlsplit(r.request.url).hostname == "localhost" else r.abort())
    try:
        login = signed_out.new_page()
        login_pair = post("auth/codex-device/start", {})
        login.goto(SITE + "/codex/connect?intent=login#" + login_pair["user_code"])
        login.wait_for_url(lambda url: urllib.parse.urlsplit(url).path == "/login")
        login.locator("#email").fill(email_address)
        login.locator("#password").fill(password)
        login.locator('form button[type="submit"]').click()
        login.wait_for_url("**/codex/connect")
        token_args = {"device_code":login_pair["device_code"]}
        assert post("auth/codex-device/token", token_args) == {"status": "pending"}
        login.locator("section form input").fill(login_pair["user_code"][-4:])
        login.locator("section form button").click()
        login.locator('section [role="status"]').wait_for()
        assert post("auth/codex-device/token", token_args)["group_id"] == 9
        assert post("auth/codex-device/ack", token_args)["status"] == "active"
        print("PASS signed-out existing account: login choice, authentication, explicit device consent and acknowledgement")
    finally:
        signed_out.close()


if __name__ == "__main__":
    dist, cert, key = map(Path, sys.argv[1:])
    sink = socketserver.ThreadingTCPServer(("127.0.0.1", 55425), Sink)
    site = ThreadingHTTPServer(("127.0.0.1", 55481), Portal)
    servers = [sink,site]
    if os.getenv("CODEX_QA_LOCAL_UPSTREAM") == "1":
        servers.append(ThreadingHTTPServer(("127.0.0.1",55482),Upstream))
    site.dist = dist.resolve()
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(cert, key)
    site.socket = tls.wrap_socket(site.socket, server_side=True)
    for server in servers:
        threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        with sync_playwright() as playwright:
            with playwright.chromium.launch() as browser:
                context = browser.new_context(ignore_https_errors=True, locale="en-US")
                context.route("**/*", lambda r: r.continue_() if urllib.parse.urlsplit(r.request.url).hostname == "localhost" else r.abort())
                run(context.new_page(), context)
    finally:
        for server in servers:
            server.shutdown()
            server.server_close()
