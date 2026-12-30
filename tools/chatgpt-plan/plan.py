# Copyright (c) 2026 Blitz contributors
# SPDX-License-Identifier: LicenseRef-MITNC-1.0
"""Windows loopback adapter for Blitz's API provider. Python 3.11+."""
import base64
import hashlib
import json
import os
import secrets
import threading
import time
import tomllib
import uuid
import webbrowser
from http.server import BaseHTTPRequestHandler, HTTPServer, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlencode, urlsplit

import jwt
import requests
import win32crypt

AUTH = "https://auth.openai.com"
API = "https://api.openai.com/v1"
HOST = "127.0.0.1"
PORT = 18761
BASE = f"http://{HOST}:{PORT}/v1"
ROOT = Path(os.environ["LOCALAPPDATA"]) / "BlitzPlan"
CONFIG = Path.home() / ".blitz" / ".env.toml"
SCOPE = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
LOCK = threading.Lock()


class Problem(Exception):
    """Safe message for the local user."""


def atomic(path, data):
    tmp = path.with_name(path.name + secrets.token_hex(8))
    with tmp.open("xb") as out:
        out.write(data)
    tmp.replace(path)


def save(account):
    secret = win32crypt.CryptProtectData(json.dumps(account).encode(), "BlitzPlan",
                                         None, None, None, 1)
    atomic(ROOT / "session.bin", secret)


def load():
    path = ROOT / "session.bin"
    if not path.exists():
        account = dict(host=uuid.uuid4().urn, key=secrets.token_urlsafe(36))
        save(account)
        return account
    return json.loads(win32crypt.CryptUnprotectData(path.read_bytes(), None, None, None, 1)[1])


def exchange(account, **fields):
    result = requests.post(AUTH + "/api/accounts/oauth/token", timeout=25,
                           allow_redirects=False, data=dict(resource=API, **fields))
    if result.status_code != 200:
        raise Problem(f"OpenAI refused sign-in or renewal ({result.status_code}). Reconnect.")
    data = result.json()
    scopes = data.get("scope", account.get("scope", "") if "refresh_token" in fields else "")
    if not {"resource.invoke", "chatgpt.tokens.use.direct"} <= set(scopes.split()):
        raise Problem("ChatGPT plan usage was not granted. Check plan eligibility and consent.")
    if data["token_type"].lower() != "bearer":
        raise Problem("Unexpected token type.")
    return dict(account, scope=scopes, token=data["access_token"],
                refresh=data.get("refresh_token") or account.get("refresh"),
                expires=time.time() + int(data["expires_in"]), id_token=data.get("id_token"))


def callback(params, state, client):
    if params.get("state") != [state]:
        raise Problem("Sign-in state mismatch.")
    if "error" in params or len(params.get("code", [])) != 1:
        raise Problem("Sign-in cancelled or denied.")
    issued = params.get("client_id", [client])
    if len(issued) != 1 or not issued[0] or issued[0] == "dynamic_agent_client":
        raise Problem("Missing registration ID.")
    if client and client != issued[0]:
        raise Problem("The registration changed.")
    return issued[0], params["code"][0]


class Quiet(BaseHTTPRequestHandler):
    timeout = 10

    def log_message(self, *args):
        pass

    def reply(self, status, body):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


def login(account):
    state, nonce, verifier = [secrets.token_urlsafe(48) for _ in range(3)]
    client = account.get("client")
    pending = []

    class Return(Quiet):
        def do_GET(self):
            url = urlsplit(self.path)
            params = parse_qs(url.query)
            if url.path != "/auth/callback" or params.get("state") != [state]:
                return self.reply(400, "Invalid callback")
            pending.append(params)
            self.reply(200, "Return to the Blitz Plan window to finish setup.")

    with HTTPServer((HOST, 0), Return) as server:
        redirect = f"http://{HOST}:{server.server_port}/auth/callback"
        digest = hashlib.sha256(verifier.encode()).digest()
        params = dict(client_id=client or "dynamic_agent_client", ext_agent_host_id=account["host"],
                      response_type="code", redirect_uri=redirect, scope=SCOPE, resource=API,
                      state=state, nonce=nonce, code_challenge_method="S256",
                      code_challenge=base64.urlsafe_b64encode(digest).decode().rstrip("="))
        if not client:
            params["agent_name_hint"] = "Blitz Plan"
        if not webbrowser.open(AUTH + "/api/accounts/authorize?" + urlencode(params)):
            raise Problem("Could not open the browser.")
        server.timeout = 1
        end = time.monotonic() + 300
        while not pending and time.monotonic() < end:
            server.handle_request()
    if not pending:
        raise Problem("Sign-in timed out.")
    issued, code = callback(pending[0], state, client)
    new = exchange(account, grant_type="authorization_code", client_id=issued, code=code,
                   code_verifier=verifier, redirect_uri=redirect)
    token = new.pop("id_token")
    key = jwt.PyJWKClient(AUTH + "/.well-known/jwks.json").get_signing_key_from_jwt(token)
    claims = jwt.decode(token, key.key, algorithms=["RS256"], issuer=AUTH, audience=issued,
                        options={"require": ["exp", "iat", "sub", "nonce"]})
    if claims["nonce"] != nonce or account.get("sub", claims["sub"]) != claims["sub"]:
        raise Problem("Identity check failed.")
    new.update(client=issued, sub=claims["sub"], email=claims.get("email", ""))
    save(new)
    return new


def access():
    with LOCK:
        account = load()
        if time.time() + 120 >= account["expires"]:
            if not account.get("refresh"):
                raise Problem("Reconnect with ChatGPT.")
            account = exchange(account, client_id=account["client"], grant_type="refresh_token",
                               refresh_token=account["refresh"])
            account.pop("id_token", None)
            save(account)
        return {"Authorization": "Bearer " + account["token"]}


def models():
    r = requests.get(API + "/models", headers=access(), timeout=25, allow_redirects=False)
    if r.status_code != 200:
        raise Problem(f"Cannot load ChatGPT models ({r.status_code}). Reconnect or check plan access.")
    items = [m for m in r.json()["models"] if m.get("visibility") == "list"]
    if not items:
        raise Problem("No models available for this account.")
    return items


def translate(body):
    out = {k: body[k] for k in ("model", "instructions", "reasoning", "text",
                               "parallel_tool_calls", "tool_choice") if k in body}
    items = body["input"]
    if isinstance(items, str):
        items = [{"role": "user", "content": items}]
    inputs = []
    tools = body.get("tools") or []
    if any(t["type"] != "function" for t in tools):
        raise Problem("This adapter supports local function tools only.")
    if tools:
        inputs.append(dict(type="additional_tools", role="developer", tools=tools))
    for item in items:
        if item.get("type") == "item_reference":
            raise Problem("The plan requires full history.")
        if item.get("role") == "system":
            item = dict(item, role="developer")
        inputs.append(item)
    return dict(out, input=inputs, stream=True, store=False)


def completed(lines):
    for line in lines:
        if not line.startswith(b"data:"):
            continue
        raw = line[5:].strip()
        if raw == b"[DONE]":
            break
        event = json.loads(raw)
        if event["type"] == "response.completed":
            return event["response"]
        if event["type"] in ("error", "response.failed", "response.incomplete"):
            error = event.get("response", {}).get("error") or event
            raise Problem("ChatGPT request failed: " + str(error.get("code", event["type"])))
    raise Problem("ChatGPT response stream was interrupted.")


class Gateway(Quiet):
    def do_GET(self):
        self.handle_api(False)

    def do_POST(self):
        self.handle_api(True)

    def handle_api(self, post):
        auth = self.headers.get("Authorization", "").encode()
        if self.headers.get("Origin") or not secrets.compare_digest(auth, self.server.auth):
            return self.reply(403, {"error": {"message": "Local authorization required"}})
        if self.path != ("/v1/responses" if post else "/v1/models"):
            return self.reply(404, {})
        try:
            if not post:
                return self.reply(200, {"object": "list", "data": [
                    dict(id=m["slug"], object="model", owned_by="openai") for m in models()]})
            size = int(self.headers.get("Content-Length", "0"))
            if not 0 < size <= 32 * 1024 * 1024:
                return self.reply(413, {})
            payload = translate(json.loads(self.rfile.read(size)))
            with requests.post(API + "/responses", headers=access(), json=payload,
                               stream=True, timeout=(15, 300), allow_redirects=False) as r:
                if r.status_code != 200:
                    error = r.json().get("error") or {}
                    return self.reply(400, {"error": {"message": error.get("message", "OpenAI request rejected")}})
                output = completed(r.iter_lines())
            self.reply(200, output)
        except Problem as exc:
            self.reply(400, {"error": {"message": str(exc)}})
        except Exception:
            self.reply(400, {"error": {"message": "Adapter error. Check connectivity and reconnect."}})


def configure(key, model):
    raw = CONFIG.read_bytes() if CONFIG.exists() else b""
    settings = tomllib.loads(raw.decode("utf-8-sig"))
    llm = settings.get("llm", {})
    if llm.get("api", {}).get("base_url") == BASE:
        return
    if set(llm) - {"provider"} or set(settings) - {"llm"}:
        raise Problem("Custom Blitz settings detected. See README for manual configuration.")
    print("Set the default Blitz provider to API (ChatGPT plan)? Existing settings will be backed up.")
    if input("Type YES to apply: ").strip() != "YES":
        raise Problem("Settings unchanged.")
    if CONFIG.exists() and CONFIG.read_bytes() != raw:
        raise Problem("Settings changed during setup. Retry.")
    CONFIG.parent.mkdir(parents=True, exist_ok=True)
    atomic(ROOT / "before.toml", raw)
    text = f"""[llm]
provider = "api"
[llm.api]
base_url = "{BASE}"
model = {json.dumps(model)}
[llm.api.apis]
"*" = "responses"
[llm.api.headers]
Authorization = "Bearer {key}"
"""
    tomllib.loads(text)
    atomic(CONFIG, text.encode())
    atomic(ROOT / "installed.toml", text.encode())


def configured(account):
    if not CONFIG.exists():
        return False
    data = tomllib.loads(CONFIG.read_text(encoding="utf-8-sig"))
    api = data.get("llm", {}).get("api", {})
    if api.get("base_url") != BASE:
        return False
    if api.get("headers", {}).get("Authorization") != "Bearer " + account["key"]:
        raise Problem("Local key mismatch. Restore the previous settings before reconnecting.")
    return True


def choose_default(catalog):
    print("\nChoose the default model for new Blitz chats.")
    print("You can switch to other available models in Blitz using the model menu or /model.\n")
    for i, model in enumerate(catalog, 1):
        print(i, model.get("display_name", model["slug"]))
    while True:
        choice = input(f"Enter the default model number (1-{len(catalog)}) and press Enter: ").strip()
        if choice in {str(i) for i in range(1, len(catalog) + 1)}:
            selected = catalog[int(choice) - 1]
            print("Selected default:", selected.get("display_name", selected["slug"]))
            return selected["slug"]
        print("Please enter a number from the list above.")


def main():
    ROOT.mkdir(parents=True, exist_ok=True)
    with ThreadingHTTPServer((HOST, PORT), Gateway) as server:
        account = load()
        if "token" in account:
            choice = input("Enter to start, R to reconnect, S to sign out: ").strip().lower()
            if choice == "s":
                if account.get("refresh"):
                    r = requests.post(AUTH + "/api/accounts/oauth/revoke", timeout=20,
                                      allow_redirects=False, data=dict(token=account["refresh"],
                                      token_type_hint="refresh_token", client_id=account["client"]))
                    if r.status_code != 200:
                        raise Problem("Revocation failed. Check connected apps in ChatGPT.")
                save(dict(host=account["host"], key=account["key"]))
                installed = ROOT / "installed.toml"
                backup = ROOT / "before.toml"
                if (installed.exists() and backup.exists() and CONFIG.exists()
                        and CONFIG.read_bytes() == installed.read_bytes()):
                    atomic(CONFIG, backup.read_bytes())
                    print("Previous provider restored. Restart the Blitz service.")
                else:
                    print("Settings left unchanged. Check your Blitz provider.")
                input("Signed out. Press Enter to exit.")
                return
        else:
            choice = "r"
        if choice == "r":
            input("Continue with ChatGPT (press Enter to open your browser) ")
            account = login(account)
        server.auth = ("Bearer " + account["key"]).encode()
        if not configured(account):
            configure(account["key"], choose_default(models()))
        print("Ready. Restart the Blitz service after setup and start a new chat.")
        print("Keep this window open while using the plan. Ctrl+C stops the adapter.")
        server.serve_forever()


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        pass
    except Problem as exc:
        input(str(exc) + " Press Enter to close.")
    except Exception as exc:
        input(f"Setup failed ({type(exc).__name__}). Check the network and that only one copy is running. Press Enter.")
