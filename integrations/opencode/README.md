# opencode-llm-router

An [OpenCode](https://opencode.ai) plugin that adds every model served by a
running [router](https://github.com/arhammahajan/router) gateway to OpenCode, as
the `router` provider. There is no model list to write by hand.

Requires OpenCode 2 or later.

## Install

```bash
opencode plugin add opencode-llm-router@latest
```

Start the router, then check that its models are listed:

```bash
opencode models
```

With `@latest`, OpenCode keeps the plugin up to date. Use
`opencode plugin remove opencode-llm-router@latest` to uninstall.

If your `opencode.json` has a `provider.router` block, delete it. OpenCode
merges any models listed there back in next to the discovered ones.

## Configure

The plugin reads environment variables when OpenCode starts:

| Variable | Default | Purpose |
| --- | --- | --- |
| `ROUTER_URL` | `http://127.0.0.1:4000` | Router origin, without `/v1` |
| `ROUTER_API_KEY` | none | API key, when the router requires one |
| `ROUTER_REFRESH_SECONDS` | `60` | How often to re-read the model list; `0` turns it off |

OpenCode runs plugins in its background service, so restart the service after
changing a variable: `opencode service restart`.

## What it does

- Reads names, context and output limits, input types, and reasoning efforts
  from the router's `/v1/models`.
- Calls each model through its upstream's native protocol (Chat Completions,
  Responses, or Anthropic Messages).
- Sends the OpenCode session ID as `x-session-id`, so the router can keep a
  session on the same upstream.
- Picks up models as local servers load them. If the router is not running when
  OpenCode starts, its models appear after the next refresh.

## License

GPL-3.0-or-later
