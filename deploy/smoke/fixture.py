import json
import sqlite3
import ssl
import sys
import time
from html.parser import HTMLParser
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urlsplit
from urllib.request import HTTPSHandler, ProxyHandler, Request, build_opener


class Registry(BaseHTTPRequestHandler):
    def do_GET(self):
        path = urlsplit(self.path)
        mint = parse_qs(path.query).get("query", [""])[0]
        if path.path != "/tokens/v2/search" or not mint.isalnum():
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps([{"id": mint, "isVerified": True}]).encode())


http = build_opener(ProxyHandler({}))


def request(path, status=200, data=None, auth=None):
    body = None if data is None else json.dumps(data).encode()
    req = Request("http://api:8080" + path, data=body, headers={
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
        **(auth or {}),
    })
    try:
        response = http.open(req, timeout=3)
    except HTTPError as error:
        response = error
    with response:
        assert response.status == status, (path, response.status, status)
        return response.headers, response.read()


class Shell(HTMLParser):
    script = None

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if tag == "script" and attrs.get("type") == "module" and attrs.get("src"):
            self.script = attrs["src"]


def account(index):
    return {"email": f"synthetic-{index}@example.invalid", "password": "offline-smoke-only"}


def login(index):
    headers, body = request("/api/v1/auth/login", data=account(index))
    payload = json.loads(body)
    assert payload["email"] == account(index)["email"] and payload["csrfToken"]
    return {
        "Cookie": headers["Set-Cookie"].split(";", 1)[0],
        "X-CSRF-Token": payload["csrfToken"],
    }


def probe(index, web):
    deadline = time.monotonic() + 30
    while True:
        try:
            health = json.loads(request("/health")[1])
            break
        except (URLError, TimeoutError):
            if time.monotonic() >= deadline:
                raise
            time.sleep(0.5)
    assert health["ok"] is True and health["executionEnabled"] is False
    assert health["agentMode"] == "parser" and health["mcpEnabled"] is True and health["sseEnabled"] is True
    request("/api/v1/events", 401)
    headers, _ = request("/mcp", 401, {"jsonrpc": "2.0", "id": 1, "method": "initialize"})
    assert "http://api:8080/.well-known/oauth-protected-resource/mcp" in headers["WWW-Authenticate"]
    discovery = json.loads(request("/.well-known/oauth-authorization-server")[1])
    assert discovery["issuer"] == "http://api:8080" and discovery["token_endpoint"] == "http://api:8080/oauth/token"
    assert json.loads(request("/oauth/token", 401, {})[1])["error"] == "invalid_client"
    request("/api/v1/not-a-route", 404)
    if web:
        headers, html = request("/")
        assert headers.get_content_type() == "text/html"
        for path in ("/plan", "/plan/", "/confirm/synthetic"):
            assert request(path)[1] == html
        parser = Shell()
        parser.feed(html.decode())
        assert parser.script, "web shell has no module script"
        url = urlsplit(parser.script)
        assert not url.scheme and not url.netloc and url.path.startswith(("/assets/", "./assets/", "assets/"))
        headers, js = request("/" + url.path.removeprefix("./").lstrip("/"))
        assert headers.get_content_type() in ("text/javascript", "application/javascript") and js
    else:
        request("/", 404)

    for previous in range(1, index):
        wallets = json.loads(request("/api/v1/wallets", auth=login(previous))[1])["items"]
        assert len(wallets) == 1 and wallets[0]["mode"] == "paper"
    created = json.loads(request("/api/v1/auth/register", 201, account(index))[1])
    assert created["id"] and created["email"] == account(index)["email"]
    auth = login(index)
    wallet = json.loads(request("/api/v1/wallets", 201, {}, auth)[1])
    assert wallet["mode"] == "paper"
    balance = json.loads(request(f"/api/v1/wallets/{wallet['id']}/deposit", 200, {"amountUsd": index}, auth)[1])
    assert balance == {"paperUsdc": index, "mode": "paper"}


if sys.argv[1] == "registry":
    server = ThreadingHTTPServer(("0.0.0.0", 443), Registry)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain("/fixture/cert.pem", "/fixture/key.pem")
    server.socket = tls.wrap_socket(server.socket, server_side=True)
    server.serve_forever()
elif sys.argv[1] == "probe":
    probe(int(sys.argv[2]), sys.argv[3] == "true")
elif sys.argv[1] == "ready":
    tls = ssl.create_default_context(cafile="/fixture/cert.pem")
    https = build_opener(ProxyHandler({}), HTTPSHandler(context=tls))
    for attempt in range(20):
        try:
            with https.open("https://api.jup.ag/tokens/v2/search?query=fixture", timeout=1) as result:
                assert json.load(result)[0]["id"] == "fixture"
            break
        except (URLError, TimeoutError):
            if attempt == 19:
                raise
            time.sleep(0.25)
elif sys.argv[1] == "db":
    with sqlite3.connect("file:/data/app.sqlite?mode=ro", uri=True) as db:
        assert db.execute("PRAGMA integrity_check").fetchall() == [("ok",)]
        assert db.execute("PRAGMA journal_mode").fetchone() == (sys.argv[2].lower(),)
        assert db.execute("SELECT email FROM users ORDER BY email").fetchall() == [
            (account(index)["email"],) for index in range(1, int(sys.argv[3]) + 1)
        ]
        assert db.execute("SELECT kind, amount_usd FROM paper_ledger ORDER BY rowid").fetchall() == [
            ("paper_faucet", index) for index in range(1, int(sys.argv[3]) + 1)
        ]
        assert db.execute("SELECT COUNT(*) FROM executions").fetchone() == (0,)
else:
    raise SystemExit("expected registry, probe or db")
