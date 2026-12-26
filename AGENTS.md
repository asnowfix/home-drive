# AGENTS.md

This file provides guidance to coding agents (Claude Code, Copilot CLI, Kiro) when working with code in this repository.

## Project status

**v0.1.0 released.** All 14 phases in `homedrive/PLAN.md` §14 are complete and tagged as `homedrive/v0.1.0`. See `RELEASE_NOTES.md` for what shipped and `homedrive/README.md` for install/usage docs. `homedrive/PLAN.md` remains the architecture reference and phase history; future work (e.g. a v0.2 feature) should still follow the phase workflow below.

Use the `homedrive-implementer` agent for phase-by-phase implementation work.

## What this project is

`homedrive` is a bidirectional Google Drive sync agent for headless ARM64 Linux (Raspberry Pi NAS), written in Go. Repo: `github.com/asnowfix/home-drive`. Conventions are borrowed from the parent [`home-automation`](https://github.com/asnowfix/home-automation) Go workspace (templated systemd, MQTT patterns, `cmd/`/`pkg/` layout).

Key design points:
- **Local disk is source of truth** (offline-first).
- Push: fsnotify watches → debouncer → job queue → rclone Drive backend.
- Pull: Drive Changes API every 30s + hourly bisync safety net.
- Conflict policy: **newer wins**, loser kept as `.old.<N>`.
- Single binary, minimal rclone import (backend `drive`, plus `local` in desktop mode only). No binary size limit, but it must run on a Raspberry Pi 3B+ alongside other workloads (see "Target hardware").
- MQTT publisher for Home Assistant integration (publish-only in v0.1).
- HTTP control endpoint on `127.0.0.1:6090`.

For architecture details (runtime topology, module layout, directory rename pairing, loop prevention, conflict algorithm), see `homedrive/PLAN.md` §3–§11.

## Build commands

```bash
make build-mac        # local Mac build for type-checking
make build-arm64      # cross-compile for the Pi (GOOS=linux GOARCH=arm64)
make build-amd64      # cross-compile for x86_64 Linux
make test-linux       # run tests inside OrbStack Ubuntu 24.04 VM (real inotify)
make test-pi          # run tests via SSH on the production Pi
make deploy-pi        # build-arm64 + scp + systemctl restart on the NAS
```

Run a single package's tests on Linux:
```bash
orb run -m dev -- go test -race ./homedrive/internal/watcher/...
```

CI invariants to verify before any PR:
```bash
# Build for the Pi (size is reported, not gated; mention notable growth in the PR)
GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" \
  -o homedrive-bin ./homedrive/cmd/homedrive
du -h homedrive-bin

# rclone backends: drive anywhere, local only in desktop code (#234).
# crypt is a transitive dependency of drive itself, so a raw binary symbol
# count is not a reliable check -- verify at the source-import level instead.
grep -rn '"github.com/rclone/rclone/backend/' homedrive/ --include='*.go' | grep -v '_test.go' \
  | grep -v 'rclone/backend/drive"' \
  | grep -vE '^homedrive/(internal/desktop/|cmd/homedrive/mount[^/]*\.go:).*rclone/backend/local"'  # must print nothing

# Desktop-only rclone packages only inside internal/desktop and cmd/homedrive/mount*.go
grep -rnE '"github.com/rclone/rclone/(vfs|vfs/[^"]*|cmd/[^"]*|fs/rc[^"]*|fs/hash)"' homedrive/ --include='*.go' \
  | grep -v '^homedrive/internal/desktop/' | grep -v '^homedrive/cmd/homedrive/mount[^/]*\.go:'  # must print nothing
```

## Target hardware

There is **no binary size limit**. The binding constraint is that homedrive
must run on a **Raspberry Pi 3B+** (4x Cortex-A53, 1 GB RAM, SD card or USB
disk) **alongside other workloads** sharing that board (e.g. a home-automation
daemon, an MQTT broker, other sync clients). In practice:

- Keep resident memory modest and bounded: no unbounded in-memory queues,
  caches or full-tree listings held longer than needed.
- Keep idle CPU near zero; batch and debounce work, avoid busy polling.
- Avoid needless disk writes (SD card wear); prefer append-only logs and
  batched store transactions.
- A change that noticeably raises memory, CPU or binary size should say so in
  the PR, with the measured figure on arm64.

## Go workspace integration

`./homedrive` is registered in `go.work`, with a `homedrive` build entry in `.goreleaser.yml` targeting `linux/arm64` and `linux/amd64`. See `homedrive/PLAN.md` §3.1 and §17.3.

## Key design decisions

**Directory rename pairing**: Cookie-paired inotify events collapse `mv dir_50k other_dir` to 1 Drive `MoveFile` call + 1 Bolt TX. See `homedrive/PLAN.md` §6.

**Loop prevention**: Store records `{path, local_mtime, ...}` after every sync; watcher events matching the last mtime (±1s) are dropped. See `homedrive/PLAN.md` §7.3.

**Conflict resolution** (`newer_wins`): `.old.<N>` suffix computed from the journal, not filesystem listing. Every conflict emits MQTT events. See `homedrive/PLAN.md` §11.

**rclone imports** — only these are allowed:
```go
_ "github.com/rclone/rclone/backend/drive"
"github.com/rclone/rclone/fs"
"github.com/rclone/rclone/fs/config"
"github.com/rclone/rclone/fs/config/configfile"
"github.com/rclone/rclone/fs/operations"
"github.com/rclone/rclone/fs/sync"
```

**Desktop mode only** (`homedrive mount`, design `homedrive/docs/design/desktop-mode.md` §6): the package `homedrive/internal/desktop` and the wiring `homedrive/cmd/homedrive/mount*.go` may additionally import the packages below (and `fs/rc` if needed), including `backend/local`, which rclone's VFS cache needs to store its data (#234). A CI grep fails on any import of them elsewhere. NAS-mode code still imports only the `drive` backend.
```go
"github.com/rclone/rclone/vfs"
"github.com/rclone/rclone/vfs/vfscommon"
"github.com/rclone/rclone/cmd/mountlib"
_ "github.com/rclone/rclone/cmd/mount2"
_ "github.com/rclone/rclone/backend/local"   // VFS cache storage
"github.com/rclone/rclone/fs/rc"
"github.com/rclone/rclone/fs/hash"           // GuardFs: guardObject.Hash(ctx, hash.Type), Hashes() hash.Set (#245)
```

`fs/hash` is needed because `fs.Object` declares `Hash(ctx, hash.Type)`: `guardObject` (the `GuardFs` object wrapper, `homedrive/docs/design/desktop-conflicts.md` §6.2) must name the type to implement it, and no rclone package re-exports it. It is already linked through `fs`, so binary size is unchanged. The CI grep covers it too.

## Code conventions (binding)

- Logging: `log/slog` JSON only. Never `fmt.Println` or `log.Print*`. Never log file contents.
- Errors: wrap with `%w`; exported sentinels use `Err` prefix; use `errors.Is`/`errors.As`.
- No `panic` outside `main` and test helper `init` functions.
- Files < 500 lines; functions < 80 lines.
- Tests: table-driven, named `TestXxx_Case`. One `_test.go` per source file.
- Tests that require real inotify cookies must skip on non-Linux: `t.Skip("requires Linux inotify cookies")`.
- Never call rclone directly in tests — use `MemFS` or `FlakyFS` mocks via the `RemoteFS` interface.
- MQTT tests use embedded `mochi-mqtt/server`; never a real broker.
- Coverage gate: > 70%.

## Development environment

Target is Linux ARM64; development is on macOS. fsnotify uses FSEvents on macOS (different semantics from inotify), so **watcher tests must run on Linux**.

This project uses **[OrbStack](https://orbstack.dev)** (not Docker Desktop) for the local Linux VM. OrbStack runs a fast, lightweight Ubuntu 24.04 VM (`dev` machine) with real inotify support. Always run watcher tests via `orb run -m dev -- ...` or `make test-linux`.

Build pipeline order — run in this order, never skip, commit only after all pass:
1. `make test` — macOS native: catches compile errors and all platform-agnostic tests including rename tests (rename pairer handles both inotify and kqueue event orderings)
2. `orb run -m dev -- go test -race ./homedrive/...` — Linux VM: real inotify, IN_MOVE_SELF, race detector
3. Commit and push — CI validates on amd64 and arm64

See `homedrive/PLAN.md` §19 and `homedrive/docs/dev-environment.md` for cross-compilation, build tags, and VS Code config.

## Skills and agent

Specialized skills in `.claude/skills/` cover: conventions, rclone imports, MQTT wrapper, watcher rename algorithm, test mocks, systemd packaging, conflict resolution, and issue creation. Read the relevant skill before implementing any feature in its area.

Use `homedrive-implementer` agent (`.claude/agents/homedrive-implementer.md`) for phase-by-phase roadmap work. Each phase = one atomic PR. Branch: `phase-N-<short-title>`.

## Phase workflow

1. Create a GitHub issue for the phase (`homedrive-issue` skill).
2. Branch `phase-N-<short-title>`.
3. Read the relevant skills.
4. Implement with tests; run `orb run -m dev -- go test -race ./homedrive/...`.
5. Verify the rclone backend allow-list and note the arm64 binary size.
6. Tick the phase in `homedrive/PLAN.md` §14.
7. Open PR, link issue, paste test output.

PRs that combine phases, skip required test scenarios from `homedrive/PLAN.md` §16.3, would not run on a Raspberry Pi 3B+ alongside other workloads, add rclone backends beyond the allow-list (`drive`; `local` in desktop code only), use unstructured logging, or add MQTT subscriptions in v0.1 are rejected.

## Release workflow (tagging)

**Any tag matching `homedrive/v*` pushed to origin is a real release**, not a
dry run: it triggers `.github/workflows/homedrive-release.yml`, which runs
GoReleaser and publishes a GitHub Release with `linux/amd64`/`linux/arm64`
`.deb`/`.tar.gz` artifacts. Don't push one casually, and never as a side
effect of testing something else.

Two tag shapes, both live under the same `homedrive/v*` glob:

- **Formal release**: `homedrive/vX.Y.Z` — a milestone or phase-completion
  release. Add a `RELEASE_NOTES.md` entry (see the `v0.1.0`/`v0.1.1` entries
  for the format) in the same PR or a follow-up before tagging.
- **Interim fix release**: `homedrive/vX.Y.Z-issueNN`, where `NN` is the
  GitHub issue number the change closes. Used for smaller fixes that need a
  real deployable build (e.g. to test on the NAS) without a full version
  bump — most PRs do **not** get one of these; only tag when a build
  actually needs to ship. No `RELEASE_NOTES.md` entry expected for this
  shape. Check `git tag --sort=-creatordate | grep homedrive` for the
  current highest tag before picking the next one.

Sequence: merge the PR first, with a merge commit (`gh pr merge <n> --merge`;
never squash or rebase, so history is not rewritten; maintainer decision
2026-12-25, earlier PRs stay squashed), **then** tag the resulting merge
commit on `main` — not the feature branch tip:

```bash
git fetch origin main --tags
git tag -a homedrive/vX.Y.Z-issueNN <merge-commit-sha> -m "<summary>"
git push origin homedrive/vX.Y.Z-issueNN
```

The release will show as a GitHub-side "draft" with an `untagged-<hash>`
URL — that's the shadow-tag pipeline's normal steady state (see the
workflow file's comments), not a broken release. Don't try to "fix" it.

If you're deploying the resulting build to the NAS to verify before tagging,
use `make deploy-pi` (or the same steps by hand): always cross-compile
locally and transfer the binary, never build on the NAS itself, so the
manual path mirrors what CI actually ships.

## Live testing on a dev host

A dev host may run a live agent against its real `local_root`. Never
install, enable or start a second agent there (`make install`,
`install-user`) and never touch its `local_root`, state or Drive data unless
the user says so; brief dispatched agents the same way. To exercise a build
against real Drive, run a separate, isolated instance. Procedure and
pitfalls: `homedrive/docs/live-testing.md`.

Local development on a host where the `homedrive` package is installed
requires the packaged services (`homedrive-desktop.service`,
`homedrive@<user>.service`) to be stopped and disabled first, so a local
build never runs next to them (commands in `live-testing.md`, "Developing on
a host with the package installed"). Ask the user before stopping them.

## Legal documents (published copy must stay in sync)

`homedrive/docs/legal/privacy-policy.md` and `terms-of-service.md` are the
source of truth for the pages published on the maintainer's GitHub Pages
site (repo `asnowfix/asnowfix.github.io`, served at
`https://github.asnowfix.fr/home-drive/legal/*.html`).
Google's OAuth consent screen (Branding page) links to the published copies.

Any change to `homedrive/docs/legal/` that is merged to `main` **MUST** be
mirrored to the published HTML in the same session: open a PR on
`asnowfix/asnowfix.github.io` with the matching edit (including the
effective date) and link the two PRs to each other. Never merge one without
the other, and never edit the published copy alone. If the change also
alters what homedrive does with Google user data (scopes, destinations,
storage), re-check the app home page `home-drive/index.html` too.

## Knowledge capture (must survive a change of machine)

Anything learned that the next session needs must be written to one of
these, committed or synced, **not** to an agent-private memory store
(`.claude/agent-memory/`, per-machine `~/.claude/projects/*/memory/`):

- **Project documentation** (`README.md`, `homedrive/docs/`, `PLAN.md`) for
  facts about the product and how to operate it.
- **Project agent instructions or skills** (this file, `.claude/skills/`,
  `.claude/agents/`) for rules and procedures every contributor or agent in
  this repo must follow.
- **User agent instructions or skills** (`~/.claude/CLAUDE.md`,
  `~/.claude/skills/`) for personal, host-specific or cross-project facts
  (which machine runs what, accounts, preferences). Mirror changes to the
  other agents as that file requires.

When a note is machine- or session-specific, decide which of the three it
belongs to before ending the session; if none fits, it is not worth keeping.

## Home network

Home devices (the NAS, the home display) and their SSH MCP servers are described in the owner's private
notes, `~/.claude/home-network/devices.md` on the owner's machines. This repository is public: never write
device addresses or hostnames here.
