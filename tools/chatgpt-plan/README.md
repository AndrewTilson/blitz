# Blitz Plan for Windows

**Legacy companion.** The Windows app built from this branch includes ChatGPT sign-in
in Settings → AI Providers → Providers & keys → OpenAI. Stop this helper before using
native sign-in. Both versions use the same Windows-protected registration.

Connect the Blitz 1.10 desktop app to an eligible ChatGPT plan using
[OpenAI's open-source sign-in flow](https://developers.openai.com/siwc/token-sharing-open-source).
This is a separate Windows companion. The standard Blitz binaries stay in place.
It uses neither Code Puppy credentials nor a paid API key. Plan limits and any
credit settings you approve in ChatGPT apply. This is experimental.

## Start

Use Python 3.11 or later on Windows. In this directory run
`python -m pip install -r requirements.txt` and then `python plan.py`.

1. Press Enter to continue with ChatGPT. Review the app name, account and usage
   permission in your browser. Return to the console after consenting.
2. Pick a model by number. Type YES to set Blitz's default provider to API.
   The launcher only updates an empty configuration or one containing just the
   default provider. For custom settings it stops. Back up your settings and use
   a separate simple configuration for setup before merging the generated
   llm.api section manually. Keep the local authorization header private.
3. Keep the console running. Restart the Blitz service via the tray after the
   initial change. Start a fresh chat and check the selected model is under API.
   Existing threads and workspace overrides may use other providers.
4. On later launches press Enter to start, R to reconnect, or S to revoke the
   session and restore unchanged generated settings. Close with Ctrl+C.
   Start this helper before using the provider. It does not start at login.

## Scope and storage

The helper listens on 127.0.0.1 port 18761. A local random bearer key is stored
in the user's .blitz/.env.toml settings. Treat it as sensitive because it allows
local plan usage while the helper runs. OAuth credentials are encrypted with
Windows user DPAPI in %LOCALAPPDATA%\BlitzPlan\session.bin. The same directory
holds before.toml and installed.toml for recovery. Local processes running as
your user can access these files. Only run this on a trusted computer.

Prompts, file excerpts and tool results included by Blitz go to OpenAI. The
helper uses the public models and Responses endpoints. It collects the full
stream before replying to Blitz. Only local function tools are supported.
Images, hosted tools and advanced workflows have not been verified. It never
falls back to API keys. To change accounts sign out and register again.
If revocation fails, manage app access in ChatGPT settings.

## Check

Run `python -m unittest -v` here. For a CLI smoke test set BLITZ_TEST_CLI to
the absolute path to blitz.exe. This uses a disposable private service and
a simulated model response. No real ChatGPT grant is needed for these tests.
