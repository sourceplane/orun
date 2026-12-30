# Orunbase for OpenCode

Connect OpenCode to your [Orunbase](https://orunbase.com) workspace, so it can
answer questions about what is deployed, what ran and what is left to do.

## Install

For OpenCode 2:

```sh
opencode plugin add orunbase
opencode mcp auth orunbase
```

The second command opens your browser. Sign in with your own Orunbase account.

## Try asking

- "Why did my last Orunbase run fail?"
- "List the services in my Orunbase workspace."
- "Show the open tasks in my Orunbase workspace."

## What it can do

It connects to Orunbase's read-only server, so it can't change anything in your
workspace. It has the same access as you, and nothing more. If you already have
an MCP server named `orunbase`, the plugin leaves yours as it is.

Each tool call goes to `mcp.orunbase.com`, where it is checked against your role,
written to your workspace's audit log and counted in its usage.

To add the Orunbase skills as well, see
[Use Orunbase skills in OpenCode](https://docs.orunbase.com/getting-started/opencode).

[Privacy policy](https://orunbase.com/privacy) · [Terms](https://orunbase.com/terms) · [Report a problem](https://github.com/sourceplane/orun/issues)
