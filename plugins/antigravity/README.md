# Orunbase for Antigravity

Connect Antigravity to your [Orunbase](https://orunbase.com) workspace, so it can
answer questions about what is deployed, what ran and what is left to do.

## Install

You need an Orunbase account and the Antigravity CLI.

```sh
git clone --depth 1 https://github.com/sourceplane/orun
agy plugin install ./orun/plugins/antigravity
```

Then open **Plugins → Installed → Orunbase** in Antigravity, press **Authenticate**
on its MCP server, and sign in with your own Orunbase account.
In the CLI, open `/plugin`, expand **orunbase** and choose **Sign in**.

If you already added Orunbase to `mcp_config.json` by hand, remove that entry, so
that you don't have two connections to the same server.

## Try asking

- "Why did my last Orunbase run fail?"
- "List the services in my Orunbase workspace."
- "Show the open tasks in my Orunbase workspace."

## What it can do

It connects to Orunbase's read-only server, so it can't change anything in your
workspace. It has the same access as you, and nothing more.

Each tool call goes to `mcp.orunbase.com`, where it is checked against your role,
written to your workspace's audit log and counted in its usage.

To add the Orunbase skills as well, see
[Use Orunbase skills in Antigravity](https://docs.orunbase.com/getting-started/antigravity).

[Privacy policy](https://orunbase.com/privacy) · [Terms](https://orunbase.com/terms) · [Report a problem](https://github.com/sourceplane/orun/issues)
