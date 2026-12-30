# Copyright (c) 2026 Blitz contributors
# SPDX-License-Identifier: LicenseRef-MITNC-1.0
"""Offline checks. Set BLITZ_TEST_CLI to opt into a local-only CLI smoke test."""
import json
import os
import subprocess
import tempfile
import threading
import unittest
from pathlib import Path
from unittest.mock import patch, MagicMock

import requests
import plan


class Tests(unittest.TestCase):
    def test_default_prompt(self):
        catalog = [dict(slug="first"), dict(slug="second", display_name="Second")]
        with patch("builtins.input", side_effect=["", "abc", "3", " 2 "]), \
             patch("builtins.print") as output:
            self.assertEqual(plan.choose_default(catalog), "second")
            self.assertIn("default model for new Blitz chats", str(output.call_args_list))
            self.assertIn("/model", str(output.call_args_list))
            output.assert_called_with("Selected default:", "Second")

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        overrides = patch.multiple(plan, ROOT=self.root, CONFIG=self.root / ".env.toml")
        overrides.start()
        self.addCleanup(overrides.stop)

    def test_secret(self):
        first = plan.load()
        self.assertEqual(first, plan.load())
        self.assertNotIn(first["key"].encode(), (self.root / "session.bin").read_bytes())

    def test_callback(self):
        p = dict(state=["ok"], code=["value"], client_id=["issued"])
        self.assertEqual(plan.callback(p, "ok", None), ("issued", "value"))
        for changes in [dict(state=["other"]), dict(error=["denied"]), dict(client_id=[]),
                        dict(client_id=["dynamic_agent_client"])]:
            with self.assertRaises(plan.Problem):
                plan.callback(dict(p, **changes), "ok", None)
        with self.assertRaises(plan.Problem):
            plan.callback(p, "ok", "other")

    @patch("plan.requests.post")
    def test_refresh(self, post):
        plan.save(dict(expires=1, refresh="old", client="id", scope=plan.SCOPE))
        post.return_value.status_code = 200
        post.return_value.json.return_value = dict(access_token="access", token_type="Bearer",
                                                   refresh_token="new", expires_in=3600)
        self.assertEqual(plan.access()["Authorization"], "Bearer access")
        self.assertEqual(plan.load()["refresh"], "new")
        plan.access()
        post.assert_called_once()
        with self.assertRaises(plan.Problem):
            plan.exchange({}, grant_type="authorization_code")

    def test_translation(self):
        out = plan.translate(dict(model="test", temperature=1, store=True,
                                  input=[dict(role="system", content="hi")],
                                  tools=[dict(type="function", name="check")]))
        self.assertTrue(out["stream"])
        self.assertFalse(out["store"])
        self.assertNotIn("temperature", out)
        self.assertEqual(out["input"][0]["type"], "additional_tools")
        self.assertEqual(out["input"][1]["role"], "developer")

    def test_incomplete(self):
        for events in [[], [b'data: {"type":"response.failed"}'], [b"data: [DONE]"]]:
            with self.assertRaises(plan.Problem):
                plan.completed(events)

    def test_config_guard(self):
        plan.CONFIG.write_text("[llm.api]\nmodel='other'")
        with self.assertRaises(plan.Problem):
            plan.configure("key", "test")

    def test_sign_in(self):
        captured = {}

        def browser(url):
            params = plan.parse_qs(plan.urlsplit(url).query)
            captured.update(params)
            query = dict(code="fake", state=params["state"][0], client_id="registered")
            threading.Thread(target=requests.get, args=(params["redirect_uri"][0],),
                             kwargs=dict(params=query, timeout=5), daemon=True).start()
            return True

        with patch("plan.webbrowser.open", browser), patch("plan.requests.post") as post, \
             patch("plan.jwt.PyJWKClient"), patch("plan.jwt.decode") as decode:
            post.return_value.status_code = 200
            post.return_value.json.return_value = dict(access_token="test", token_type="Bearer",
                id_token="test-id", refresh_token="refresh", expires_in=3600, scope=plan.SCOPE)
            decode.side_effect = lambda *a, **kw: dict(sub="subject", nonce=captured["nonce"][0])
            account = plan.login(plan.load())
            self.assertEqual(account["client"], "registered")
            self.assertEqual(post.call_args.kwargs["data"]["client_id"], "registered")
            self.assertEqual(decode.call_args.kwargs["audience"], "registered")
            self.assertEqual(captured["client_id"], ["dynamic_agent_client"])
            decode.side_effect = lambda *a, **kw: dict(sub="subject", nonce="incorrect")
            with self.assertRaises(plan.Problem):
                plan.login(account)
            self.assertEqual(plan.load(), account)
            self.assertEqual(captured["client_id"], ["registered"])

    def test_http(self):
        with plan.ThreadingHTTPServer((plan.HOST, 0), plan.Gateway) as server:
            server.auth = b"Bearer local-test"
            threading.Thread(target=server.serve_forever, daemon=True).start()
            try:
                self.exercise(server.server_port)
            finally:
                server.shutdown()

    def exercise(self, port):
        url = f"http://127.0.0.1:{port}/v1"
        self.assertEqual(requests.get(url + "/models", timeout=2).status_code, 403)
        cli = os.getenv("BLITZ_TEST_CLI")
        text = dict(type="output_text", text="PLAN_TEST_OK", annotations=[])
        msg = dict(type="message", id="msg_test", role="assistant", status="completed", content=[text])
        response = dict(id="resp_test", object="response", status="completed", model="gpt-5",
                        output=[msg], usage=dict(input_tokens=20, output_tokens=3, total_tokens=23))
        event = dict(type="response.completed", response=response)
        fake = MagicMock(status_code=200)
        fake.iter_lines.return_value = [b"data: " + json.dumps(event).encode()]
        send = requests.post
        with patch.object(plan, "BASE", url), patch("builtins.input", return_value="YES"), \
             patch.object(plan, "access", return_value={}), \
             patch.object(plan, "models", return_value=[dict(slug="gpt-5")]), \
             patch("plan.requests.post") as post:
            post.return_value.__enter__.return_value = fake
            plan.configure("local-test", "gpt-5")
            self.assertTrue(plan.configured(dict(key="local-test")))
            if cli:
                work = self.root / "work"
                work.mkdir()
                with plan.CONFIG.open("a") as f:
                    f.write('\n[sandbox]\nshell = "off"\n')
                run = subprocess.run([cli, "--local", "--config", str(self.root),
                                      "-p", "Say hello"],
                                     cwd=work, timeout=30, capture_output=True, text=True)
                self.assertIn("PLAN_TEST_OK", run.stdout, run.stderr[-600:])
            else:
                r = send(url + "/responses", headers={"Authorization": "Bearer local-test"},
                         json=dict(input="hello", model="gpt-5"), timeout=4)
                self.assertEqual(r.json(), response)
            self.assertEqual(post.call_args.args[0], plan.API + "/responses")
            self.assertTrue(post.call_args.kwargs["json"]["stream"])


if __name__ == "__main__":
    unittest.main()
