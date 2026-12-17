# OpenCode MCP setup for mctest

Add the `mctest` proxy to `C:\Projects\.opencode\opencode.json`.

Why that file: the Minecraft MCPs (including `mctest`) only load when the session
working directory is under `C:\Projects`. The mctest **daemon** itself is
location-independent - it keeps running and serving wherever it was started.

```json
{
  "mcp": {
    "mctest": {
      "type": "local",
      "command": ["mctest", "mcp"],
      "environment": {
        "MCTEST_CREDENTIAL_FILE": "C:\\Users\\marcus panget\\AppData\\Local\\mctest\\credentials\\agents\\opencode.token",
        "MCTEST_DAEMON_URL": "http://127.0.0.1:24817"
      },
      "enabled": true
    }
  }
}
```

Notes:

- Create the agent credential first: `mctest auth create-agent opencode`.
- The proxy receives **only its own token file** - never the admin token or any
  other data-root secret. Its abilities are whatever the daemon grants that
  agent credential.
- `MCTEST_DAEMON_URL` defaults to `http://127.0.0.1:24817` (the loopback API);
  set it only if `daemon_port` was changed.
- The proxy registers one session per launch and closes it on exit; concurrent
  OpenCode sessions each get their own session and their own temporary
  instances.
