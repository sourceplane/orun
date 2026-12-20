# Roadmap

This roadmap describes the direction of orun over the next few releases. It is
a statement of intent, not a commitment: items move as we learn. Every item
here traces to a design spec under [`specs/`](specs/), which is the detailed
record of what is planned and what has landed.

orun is the open-source (MIT) CLI for platform discipline as code. Orunbase is
built on it, and orun works without it. The roadmap follows the same four
pillars as the docs: declare, package and evolve, ground agents, and verify,
plan, execute.

Dates are indicative. The project ships continuously; a minor version is cut
whenever a milestone lands. The current release is v2.97.0 (2026-12-18).

## Recently shipped (v2.59 to v2.97, September to December 2026)

The [release notes](https://orun.dev/docs/release-notes/) have the detail for
each version; [CHANGELOG.md](CHANGELOG.md) has the summary table.

**Declare**

- **Environments describe themselves.** `environments.<name>.url`, `links`
  and `description` in `intent.yaml`; every declared environment is a catalog
  `Environment` entity (v2.77).
- **Sharper change detection.** A dependency edge sets its own mode,
  `change.inputs` covers files outside a component, and `--changed` plans
  against the working tree (v2.62). An entity named like a component no
  longer hides that component in the catalog (v2.89).

**Package and evolve**

- **Baselines build in stages.** A resumed build redoes the phase you name
  and reports failed lanes as data (v2.59 to v2.61); `orun baseline new
  --from` continues a bootstrap resolved in the console (v2.74); a build
  reports the repository, epic, pull requests and addresses it made (v2.86);
  and a build can stop after its scaffold stage and run its live stage later
  (v2.90).
- **Work lives in the repository or the tracker.** `orun work` and the `work:`
  section of `intent.yaml` are removed; designs live under `specs/epics/`,
  task contracts under `tasks/`, and work is tracked in Orunbase or a
  connected tracker (v2.82).

**Ground agents**

- **Skills where your client looks.** `orun skills pull --client` writes
  whole skill bundles for Claude Code, Codex, Cursor and VS Code, and `orun
  skills status` compares the skills on disk with the registry (v2.63). A
  session loads only the skills whose `appliesTo` names its agent type
  (v2.93).
- **Grounded, resumable sessions.** `orun agent serve` grounds a session on
  its task's branch, and a successor session resumes the conversation and
  unpushed work (v2.91). The implementer agent type works the platform plane
  (v2.92), and a session's harness gets its pull request's manifest line,
  with the skill revisions it loaded (v2.94).
- **Live previews.** A component declares how it runs itself
  (`spec.preview`), `orun preview` runs it, and a coding session keeps it up
  (v2.96).

**Verify, plan, execute**

- **Deterministic plans.** `orun plan` is byte-identical for identical inputs
  (v2.72.1), and `orun run <id>` runs the plan `orun plan` printed (v2.75).
- **Lanes.** `execution.lanes` groups jobs into the units a runner takes,
  with `orun run --lane`, a lane matrix for GitHub Actions, and a whole plan
  on the lane scheduler (v2.76 to v2.78).
- **Cheaper coordination.** A waiting job folds the run's events onto the
  state it keeps instead of re-reading the run, and `status --watch`, `logs`
  and `tui` read through the same view (v2.78.1, v2.79).
- **Caches and live logs.** Run caches survive crashes and slow links, with
  `orun cache` to bound them (v2.81); a remote run's steps and logs reach
  Orunbase as they run (v2.83, v2.85).
- **Landings check themselves.** `orun.pr/land@v1` `checks: local` runs
  `orun validate` and `orun plan` in the build box before it merges (v2.88).

**Platforms and docs**

- **Windows without WSL.** Releases carry `windows/amd64` and
  `windows/arm64` zips and a PowerShell installer (v2.97).
- **Platform discipline as code.** The docs, README and `orun --help` are
  organised around the four pillars (v2.73).

Two items from the previous roadmap had already landed: Workflows v3 (one
language, one binary) shipped in v2.35, and the bootstrap hardening it listed
shipped across v2.59 to v2.90.

## Now

- **Native coordination, the rest.** The event-log reads above have shipped;
  what remains is the move from the REST claim dialect to an append-events
  client over the content-addressed store, with content-addressed job
  results. Spec: `specs/orun-native-coordination/`.
- **Documentation parity.** Every command has a reference page, every
  release has notes, and the site is rebuilt on each release. This roadmap
  entry is itself a promise to keep the documentation current.

## Next

- **The orun TUI v2.** `orun tui-next` graduates from preview once it covers
  the surfaces of `orun tui`. Spec: `specs/orun-tui-v2/`.
- **Scorecards.** Versioned scorecard definitions evaluated over the catalog
  entity envelope and live execution data, producing derived maturity levels.
  Spec: `specs/orun-scorecards/` (draft, not yet scheduled).

## Later and under consideration

- **Compositions authored as `intent.yaml`.** Collapse the last naming
  distinction between platform intent, component intent, and golden-path
  intent.
- **Affected-set worker.** Serve change detection from the platform rather
  than recomputing it in every CI job. Spec: `specs/orun-affected-worker/`
  (under review, not a current requirement).
- **Additional runners.** Beyond local, Docker, and GitHub Actions.

## How to influence the roadmap

Open a [feature request](https://github.com/sourceplane/orun/issues/new?template=feature_request.yml)
or start a [discussion](https://github.com/sourceplane/orun/discussions).
Larger proposals become specs; see [CONTRIBUTING.md](CONTRIBUTING.md).
