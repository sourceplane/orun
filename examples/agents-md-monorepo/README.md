# AGENTS.md in a monorepo: which files does each tool load?

A small monorepo with three `AGENTS.md` files, and a probe that shows which of
them a coding CLI really sends to its model. It goes with the post
[AGENTS.md in a monorepo: which file wins?](https://sourceplane.ai/blog/agents-md-monorepo)

```text
repo/
├── AGENTS.md                 # rules for every package
└── packages/
    ├── api/AGENTS.md         # only what is different in api
    └── web/AGENTS.md         # only what is different in web
```

## What the probe does

`probe/mock.mjs` stands in for the model's API. It tells the tool to read
`packages/api/src/routes.ts`, then says "done", and records which files' marker
lines arrived with each request. No model runs, so the probe shows what a tool
**loads**, not whether a model **follows** it.

## Results

Run on December 27, 2026, on Linux, in each tool's non-interactive mode, with
no `CLAUDE.md` in the repository.

| Tool | Started in the root | Then reads a file in `packages/api` | Started in `packages/api` |
|---|---|---|---|
| Claude Code 2.1.358 | root | adds api | root, then api |
| Codex CLI 0.180.0 | root | nothing added | root, then api |
| Gemini CLI 0.74.1, with `AGENTS.md` added to `context.fileName` in the user's settings | root | adds api | root, then api |
| OpenCode 1.19.6 | root | adds api | api, then root |

## Run it yourself

You need Docker. The tools run in a container with no network, an empty home
directory and no credentials.

```bash
mkdir -p /tmp/clis && docker run --rm -v /tmp/clis:/clis -w /clis node:22-bookworm \
  npm install @anthropic-ai/claude-code @openai/codex @google/gemini-cli opencode-ai

# from this directory
docker run --rm --network none -v /tmp/clis:/clis:ro -v "$PWD":/example:ro \
  -e PATH=/clis/node_modules/.bin:/usr/local/bin:/usr/bin:/bin \
  node:22-bookworm /example/probe/run.sh codex .
```

The arguments are the tool (`claude`, `codex`, `gemini` or `opencode`) and the
directory to start it in (`.`, `packages/api` or `packages/web`).
