# PLAN — `homedrive`: bidirectional Google Drive sync for Linux NAS

> Execution document for Claude Code, aligned with the conventions of
> `github.com/asnowfix/home-automation` (Go workspace, `cmd/`, `pkg/`,
> `hlog`, templated systemd, MQTT, goreleaser).

---

## 1. Goal & scope

Replace paid Dropbox with a **headless ARM64** Google Drive client
(Raspberry Pi NAS) providing:

- **Offline-first** storage (the external disk is the local source of truth).
- **Real-time push** of local modifications to Drive (on file close).
- **Periodic pull** of remote modifications (Drive Changes API every 30s).
- Conflict policy: *newer wins*, the loser kept as `.old.<N>`.
- Exclusion filters (editor caches, `.git`, temp files).
- Templated systemd service per user, env in `/etc/default/`.
- HTTP control endpoint, structured `slog` logs, MQTT for Home Assistant.
- **Minimal** rclone import (only `backend/drive` + `fs/sync`).
- `--dry-run` mode available from day 1.
- **Efficient directory rename handling** (single Drive call, not 50k).
- MQTT wrapper designed for future cross-device sync (peer discovery, lock
  coordination, conflict voting).

Out of scope for v0.1: multi-pair sync, GUI, Windows, macOS, Google
Docs/Sheets/Slides binary export (skipped + warned), cross-device peer sync
(designed for, not implemented).

---

## 2. Decisions locked in

| Topic | Decision |
|---|---|
| Project name | `homedrive` |
| inotify library | `fsnotify/fsnotify` (no spike, well-known patterns) |
| Pull strategy | Drive Changes API every 30s + hourly bisync safety net |
| Config format | YAML rich + `/etc/default/homedrive` minimal for systemd |
| Config file location | Per-user XDG path `~/.config/homedrive/config.yaml`, resolved via `os.UserConfigDir()` at runtime (`defaultConfigPath()` in `main.go`); falls back to `/etc/homedrive/config.yaml` only if `UserConfigDir()` itself errors. Matches the templated `homedrive@%i.service` per-user model; the systemd unit's `ExecCondition` gates startup on this path existing. |
| HTTP control port | `6090` (loopback) |
| Dry-run | Supported from Phase 0 (`--dry-run` flag, no remote writes) |
| Google native files | Skip + log warning, out of scope v0.1 |
| MQTT publisher | `eclipse/paho.mqtt.golang` wrapped in `internal/mqtt/` |
| Audit log retention | JSONL + logrotate weekly, keep 12 |
| Quota full behavior | Stop pushes, keep pulls running, MQTT alert |
| sysctl `inotify.max_user_watches` | Set at package install (postinst), not via systemd |
| Home Assistant integration | Enabled, MQTT discovery |
| Directory rename handling | Cookie-paired event detection, single Drive `MoveFile` call |
| Dev environment | macOS host + OrbStack Ubuntu VM for Linux tests |
| Drive Changes API client | Low-level `google.golang.org/api/drive/v3` client (already a transitive rclone dependency, zero extra binary size), authenticated by reading the OAuth2 token rclone already stores in `rclone.conf` -- not an rclone package, so outside the `homedrive-rclone-import` allow-list scope; see Phase 15 (§14) |

---

## 3. Target architecture

### 3.1 Repo layout

New Go module at the repo root, alongside `myhome/`, `myip/`, `myzone/`:

```
homedrive/
├── cmd/
│   └── homedrive/main.go      # binary (cobra: `homedrive run`, `homedrive ctl ...`)
├── internal/
│   ├── watcher/               # fsnotify recursive + per-path debouncer + dir-rename pairing
│   ├── syncer/                # push/pull logic + conflict resolution
│   ├── rcloneclient/          # minimal wrapper around rclone libraries
│   ├── store/                 # local journal (BoltDB) + .old.<N> index
│   ├── config/                # loader for /etc/default + YAML + flags
│   ├── http/                  # /status /pause /resume /resync /reload
│   └── mqtt/                  # paho wrapper, HA discovery, future peer sync
├── pkg/
│   └── homedrive/             # public types (reusable by myhome if needed)
├── linux/
│   ├── homedrive@.service     # templated systemd unit (per user)
│   ├── homedrive.default      # /etc/default/homedrive sample
│   ├── homedrive.logrotate    # /etc/logrotate.d/homedrive
│   ├── 99-homedrive-inotify.conf  # /etc/sysctl.d/ tuning
│   └── postinst.sh            # applies sysctl + creates /var/lib /var/log
├── docs/
│   ├── architecture.md
│   ├── home-assistant.md
│   ├── conflict-resolution.md
│   ├── directory-rename.md
│   ├── dev-environment.md
│   └── manual-validation.md
├── README.md
└── PLAN.md                    # this document, copied to module root
```

Add `./homedrive` to `go.work`. Add a `homedrive` build entry in
`.goreleaser.yml` targeting `linux/arm64` and `linux/amd64`.

### 3.2 Runtime topology

```
┌────────────────────────────────────────────────────────────┐
│  homedrive run (single process)                            │
│                                                            │
│  watcher (fsnotify) ──events──▶ debouncer (per-path)      │
│                              ▲   + dir-rename pairer       │
│                              │                             │
│                              ▼                             │
│                          job queue                         │
│                              │                             │
│  pull ticker (30s, Changes API) ───▶ syncer (workers)     │
│  bisync ticker (1h, safety net) ───▶                      │
│                              │                             │
│                              ├─▶ rclone lib (drive only)  │
│                              ├─▶ store (Bolt)             │
│                              ├─▶ mqtt.Publisher (paho)    │
│                              └─▶ slog                     │
│                                                            │
│  http server: /status /pause /resume /resync /reload      │
│              /healthz /metrics                             │
└────────────────────────────────────────────────────────────┘
```

---

## 4. Configuration

### 4.1 `/etc/default/homedrive` (consumed by systemd)

```sh
# Variables consumed by systemd (homedrive@.service).
# Rich config lives at the per-user path below (§4.2); no path variable
# is needed here since the binary resolves it itself via
# os.UserConfigDir().
HOMEDRIVE_LOG_LEVEL=info
HOMEDRIVE_LOG=stderr
```

Optional per-user override file `/etc/default/homedrive.<user>` (loaded with
`-` prefix in `EnvironmentFile=` so it's optional).

### 4.2 `~/.config/homedrive/config.yaml` (rich config)

Canonical location: the per-user XDG config directory, i.e.
`~/.config/homedrive/config.yaml` for the user the `homedrive@<user>.service`
instance runs as (e.g. `/home/fix/.config/homedrive/config.yaml` for
`homedrive@fix.service`). `defaultConfigPath()` in `cmd/homedrive/main.go`
resolves this via `os.UserConfigDir()` at runtime -- it is **not** passed on
the command line by the systemd unit, avoiding the `%h` specifier (which
resolves to `/root` in system units regardless of `User=`). If
`os.UserConfigDir()` itself fails (unset `$HOME`, no `os/user` entry),
`defaultConfigPath()` falls back to `/etc/homedrive/config.yaml`, but this
fallback is not part of the supported install path -- the templated
`homedrive@%i.service` unit's `ExecCondition` only checks the per-user path.
Override either default with `homedrive run --config <path>`.

```yaml
local_root: /mnt/external/gdrive
remote: gdrive:
rclone_config: /home/fix/.config/rclone/rclone.conf

watcher:
  debounce: 2s
  dir_rename_pair_window: 500ms
  exclude:
    - "**/.git/**"
    - "**/.svn/**"
    - "**/.hg/**"
    - "**/.DS_Store"
    - "**/Thumbs.db"
    - "**/desktop.ini"
    - "**/*.swp"
    - "**/*.swo"
    - "**/*~"
    - "**/.#*"
    - "**/~$*"
    - "**/.~lock.*"
    - "**/node_modules/**"
    - "**/.venv/**"
    - "**/__pycache__/**"
    - "**/.idea/**"
    - "**/.vscode/**"
    - "**/*.tmp"
    - "**/*.partial"
    - "**/*.crdownload"

push:
  workers: 2
  retry:
    max_attempts: 5
    initial_backoff: 5s
    max_backoff: 5m

pull:
  changes_api_interval: 30s
  bisync_interval: 1h

conflict:
  policy: newer_wins         # newer_wins | local_wins | remote_wins | manual
  old_suffix_format: ".old.%d"
  retention:                 # see §11.5; omit the whole block for the defaults below
    max_per_file: 3          # keep N newest .old.<N> siblings per base file; 0 = unlimited
    max_age: 0s               # expire siblings older than this; 0s = never (default)
    sweep_interval: 24h        # periodic full-journal sweep; 0s = disabled
  repair_chains: true        # one-time collapse of pre-existing nested chains (see §11.5)

state:
  path: /var/lib/homedrive/state.db
  audit_log: /var/log/homedrive/audit.jsonl

http:
  listen: 127.0.0.1:6090
  metrics: true
  auth_token: ""            # required (fail-closed) if listen is non-loopback
  ctl_timeout: 10s          # default `homedrive ctl` HTTP timeout; overridden by --timeout

mqtt:
  enabled: true
  broker: tcp://192.168.1.2:1883
  client_id_prefix: homedrive
  base_topic: homedrive
  ha_discovery_prefix: homeassistant
  publish_interval: 30s
  qos: 1

logging:
  level: info               # error | warn | info | debug
  format: json              # text | json

quota:
  warn_pct: 90              # MQTT warning above this
  stop_push_pct: 99         # stop pushes, keep pulls

dry_run: false              # if true, no remote writes; CLI flag overrides
```

Hot reload via `SIGHUP` or `POST /reload`.

---

## 5. Watcher: design notes (no spike)

`fsnotify/fsnotify` is the chosen library. The patterns below are well-known
and don't require a benchmarking spike — they are documented here as binding
implementation notes.

### 5.1 Recursive watching

fsnotify on Linux is not natively recursive. Standard pattern:

1. At startup: `filepath.WalkDir(local_root)`, call `Watcher.Add` on every
   directory.
2. On `Create` event for a directory entry: `Watcher.Add` on the new
   directory before any of its children can fire events.
3. On `Remove` event for a watched directory: kernel removes the watch
   automatically; no action needed.
4. Honor exclusion globs at watch-add time AND at event emission time
   (defense in depth — globs may match files inside watched directories).

### 5.2 Debouncing

Per-path timer (`time.AfterFunc`) reset on each event. Default window 2s.
A path with many writes in burst → single event emitted 2s after the last
write. Editor saves (vim swap, LibreOffice lock) handled by exclusion globs
plus the debouncer.

### 5.3 Inode/mtime guard

Before emitting an event downstream, the watcher consults the store. If
`mtime` and `size` match the last recorded sync within 1s tolerance, the
event is dropped — it is a self-induced echo from a recent pull.

---

## 6. Directory rename: efficient handling

This is the most performance-critical edge case. A naive implementation
turns `mv dir_50k other_dir` into 50k+ DELETE/CREATE events and 50k Drive
API calls. The design below collapses this to **one event, one Drive call,
one Bolt transaction**.

### 6.1 Detection

When a directory is renamed within a watched tree, inotify emits paired
events with a shared **cookie**:

- `IN_MOVED_FROM` on the source parent (cookie=N, name=`dir_50k`)
- `IN_MOVED_TO` on the destination parent (cookie=N, name=`dir_50k`)

fsnotify exposes these as `Rename` then `Create` events on the parents,
preserving the cookie in `event.Op`. The watcher's **rename pairer**
buffers `Rename` events for `dir_rename_pair_window` (default 500ms) and
matches them with subsequent `Create` events by cookie.

### 6.2 Action when paired

A successful pair within the window emits a single `DirRename{from, to}`
event to the syncer:

- The rename pairer **removes the old subtree watches** and **adds new ones**
  (paths changed; existing watches are still valid by inode but produce
  events with wrong path strings).
- All subsequent `Rename`/`Create` events from the children of `dir_50k`
  arriving in the window are **suppressed** — they are redundant.
- A `cookie_seen` set deduplicates against late-arriving paired events.

### 6.3 Action when unpaired

If `Rename` is not matched within the window (cross-mount move, source moved
out of the watched tree, dest moved in from outside): fall back to standard
delete-or-create handling per file. This is the slow path but correct.

### 6.4 Syncer behavior on `DirRename`

```
1. Drive: operations.MoveFile(remoteFromID, newParentID, newName)
   — Drive treats this as a parent-ID metadata change, O(1) regardless of
   subtree size, single API call.
2. Store: single Bolt transaction rewriting all keys with prefix `from/`
   to prefix `to/`. Implementation: open a cursor on the prefix, batch
   put/delete pairs in one TX.
3. Audit log: one JSONL line `{op: dir_rename, from, to, files_count}`.
4. MQTT: one event `dir_rename`, no per-file events.
```

### 6.5 Edge cases documented

- **Rename across different mount points**: inotify cannot pair (different
  inode space). Falls back to delete+create handling. Documented in
  `docs/directory-rename.md`.
- **Rename of unwatched dir into watched tree**: only `Create` arrives, no
  paired `Rename`. Treated as recursive create (full Walk + push).
- **Rapid double-rename within window**: pairer matches by cookie order;
  the second pair is processed independently after the first's `Create`
  is consumed.
- **Conflict during rename**: if the destination already exists remotely,
  apply standard conflict resolution per §9 on the directory itself
  (rare; documented as known limitation in v0.1).

### 6.6 Test scenarios (mandatory)

- `mv dir_with_50k_files dest` → exactly 1 Drive call, < 100ms watcher latency.
- `mv` then `mv` back within 1s → 2 paired events handled correctly.
- `mv` across mount points → falls back gracefully, no event lost.
- `mv` of a directory containing 1 excluded file → still 1 paired event,
  the excluded file is not synced anyway.

---

## 7. Pull strategy: hybrid Changes API + bisync

### 7.1 Drive Changes API (primary path, 30s latency)

- On startup: `changes.getStartPageToken` if no token persisted in Bolt.
- Loop: every 30s, call `changes.list(pageToken=...)`, persist new
  `nextPageToken` after successful processing of all changes.
- Each `Change` is dispatched to the syncer like a local event would be,
  but flagged as `origin=remote` to avoid loop-back.
- Token rejected by Drive → reset via `getStartPageToken` + emit MQTT
  warning. Two underlying causes both trigger this, wrapped in the same
  `rcloneclient.ErrGone` sentinel so callers only need one `errors.Is`
  check: the classic HTTP 410 GONE (Drive once recognized the token and it
  has since expired), and *any* HTTP 400 from `changes.list` (Drive never
  recognized the token at all -- e.g. a corrupted value or one from an
  incompatible/old token-shape convention, such as a pre-migration
  binary's stub token surviving an upgrade). The 400 case additionally
  wraps `rcloneclient.ErrTokenRejected` so the log line and MQTT event
  text can distinguish it from the 410 case (issue #64).
  Every 400 on this call is treated as token-related rather than trying to
  distinguish "bad pageToken" from other 400 causes: neither a
  machine-readable field (`apierror.APIError`'s `BadRequest` field
  violations, which Drive's classic Discovery-document error format never
  populates) nor the error message text reliably names the parameter in
  Drive's actual responses -- confirmed against a live production
  incident where a stale stub token came back as a generic
  `googleapi: Error 400: Invalid Value, invalid` with no field name at
  all. This is safe specifically because `pageToken` is the only
  runtime-varying input to this call (`SupportsAllDrives`/`Fields` are
  hardcoded); see `isBadPageTokenErr`'s doc comment in
  `internal/rcloneclient/driveapi.go` for the full investigation trail
  and the self-limiting behavior if a 400 is ever *not* about the token
  (the post-reset retry, run against a freshly-minted token, fails loudly
  instead of masking the real cause). A 403 (e.g. `rateLimitExceeded`) is
  *not* treated as recoverable and is not reset.

### 7.2 Bisync (safety net, 1h)

- Hourly full directory diff to catch any drift caused by bugs, crashes,
  or missed events.
- Acquires a global write lock (`sync.RWMutex`) blocking push/pull workers
  during execution.
- Records duration, files changed, conflicts found in audit log.

### 7.3 Loop prevention

When a remote change downloads file X, the watcher will fire `WRITE` for X.
Without care, this re-uploads X.

Solution: every successful sync writes to `store/`:
`{path, local_mtime, remote_mtime, remote_md5, remote_id, last_synced_at, last_origin}`.

The syncer ignores any incoming watcher event whose `mtime` matches the
last-recorded `local_mtime` for that path (within 1s tolerance).

---

## 8. MQTT wrapper

### 8.1 Goals

- Lightweight publish-only initially (HA Discovery + state + events).
- Designed so future enrichment (cross-device sync, peer discovery, lock
  coordination) is a non-breaking interface extension.
- Hide `paho.mqtt.golang` behind a stable internal API so swapping libraries
  later is local to one package.

### 8.2 Initial API (v0.1)

```go
// internal/mqtt/mqtt.go
package mqtt

type Config struct {
    Broker            string        // tcp://host:1883
    ClientIDPrefix    string        // homedrive
    BaseTopic         string        // homedrive
    HADiscoveryPrefix string        // homeassistant
    QoS               byte          // 0|1|2
    KeepAlive         time.Duration
    ReconnectMax      time.Duration
    Username, Password string       // optional
}

type Publisher interface {
    Publish(topic string, qos byte, retain bool, payload any) error
    PublishJSON(topic string, payload any) error
    Topic(parts ...string) string  // builds <base>/<host>/<user>/<parts...>
    Close(ctx context.Context) error
}

type Client struct { /* unexported */ }

func New(cfg Config, host, user string, log *slog.Logger) (*Client, error)
```

Key behaviors:

- LWT set on `Connect()`: `<base>/<host>/<user>/online` payload `offline`,
  retain=true.
- After successful connect: publish `online` (retain=true).
- Auto-reconnect with exponential backoff via paho's `OnConnectionLost`.
- `PublishJSON` marshals with `encoding/json`, sets QoS from config.
- `Topic` is a small helper that builds path-style topics consistently.
- All publishes are non-blocking; errors logged + counted in metrics.

### 8.3 Designed-in extension points (NOT implemented in v0.1)

The package is shaped so future features add interfaces without modifying
existing call sites:

```go
// Future: cross-device peer discovery & sync
type Subscriber interface {
    Subscribe(topic string, qos byte, handler MessageHandler) error
    Unsubscribe(topic string) error
}

type PeerCoordinator interface {
    AnnouncePresence(ctx context.Context) error          // retained presence on peers/<host>
    Peers(ctx context.Context) ([]Peer, error)
    AcquireLock(ctx context.Context, key string) (Lock, error)
    ProposeConflictResolution(ctx context.Context, ...) (Decision, error)
}

// Client will implement these interfaces when the features land.
// Existing Publisher consumers are unaffected.
```

Reserved future topic namespace (documented now to prevent accidental
collisions):

| Topic | Purpose | Phase |
|---|---|---|
| `homedrive/peers/<host>` | retained presence beacon | future |
| `homedrive/locks/<key>` | distributed mutex | future |
| `homedrive/sync/proposals/<id>` | conflict resolution voting | future |
| `homedrive/sync/decisions/<id>` | resolution outcome | future |

### 8.4 Why not reuse `mymqtt`

`mymqtt` from the repo provides bidirectional MQTT plumbing (lazy connect,
subscriptions, RPC) tailored to Shelly device interactions. `homedrive`
v0.1 is publish-only and benefits from a thinner dependency surface.
A future migration to `mymqtt` is possible if cross-device sync needs its
RPC features — `homedrive`'s `Publisher` interface stays stable.

---

## 9. MQTT structure for Home Assistant

### 9.0 Status document (v2, issue #141)

> **Correction.** Phases 9 and 13 recorded per-entity state publishing and HA
> Discovery as shipped, but `mqtt.NewStatePublisher` and `PublishDiscovery`
> had no non-test callers: no state was ever published (found by the status
> v2 design, issue #141). The per-entity topics of §9.1 are **not
> published**. HA Discovery remains unwired (follow-up).

The agent publishes ONE retained JSON document, schema `"2.0"`, on
`homedrive/<host>/<user>/status` (QoS 1) every `mqtt.publish_interval`
(default 30s), at start and on `/reload`. It carries 1h/24h/7d counters
(files/bytes up/down, errors with `errors_up`/`errors_down`, conflicts,
starts) backed by 5-minute buckets persisted in the Bolt `stats` bucket
(8-day retention, flushed every tick and on shutdown), `last_push`/
`last_pull`/`last_poll`/`last_activity`, `last_error`, `bisync`, `local`
and a cached `quota_used_pct`. The wire contract, field table, consumer
rules and example documents are in `docs/design/status-v2.md`. The `auth`
object and the startup reorder (`state:"starting"`/`"error"`) are #142.

### 9.1 State entities (HA Discovery)

Base topic: `homedrive/<hostname>/<user>/`. Auto-discovery via
`homeassistant/<component>/homedrive_<host>_<user>_<entity>/config`,
published `retain=true` at startup and on `/reload`.

| Entity | HA component | State topic | Notes |
|---|---|---|---|
| Status | sensor | `.../status` | `running`, `paused`, `error`, `quota_blocked` |
| Last push (timestamp) | sensor | `.../last_push` | ISO8601, `device_class: timestamp` |
| Last pull (timestamp) | sensor | `.../last_pull` | ISO8601 |
| Pending uploads | sensor | `.../queue/pending_up` | int |
| Pending downloads | sensor | `.../queue/pending_down` | int |
| Conflicts (24h) | sensor | `.../conflicts_24h` | int, rolling window |
| Bytes uploaded (24h) | sensor | `.../bytes_up_24h` | bytes |
| Bytes downloaded (24h) | sensor | `.../bytes_down_24h` | bytes |
| Drive quota used | sensor | `.../quota_used_pct` | %, `device_class: data_size` |
| Online | binary_sensor | `.../online` | LWT, `device_class: connectivity` |

All entities share a `device` block linking them in HA UI:
```json
"device": {
  "identifiers": ["homedrive_<host>_<user>"],
  "name": "homedrive (<user>@<host>)",
  "sw_version": "<semver>",
  "model": "homedrive",
  "manufacturer": "asnowfix/home-automation"
}
```

### 9.2 Events (for HA automations)

Topic: `homedrive/<host>/<user>/events/<type>` (QoS 1, retain false).

Types: `push.success`, `push.failure`, `pull.success`, `pull.failure`,
`conflict.detected`, `conflict.resolved`, `dir_rename`, `quota.warning`,
`quota.exhausted`, `oauth.refresh_failed`, `bisync.delete_blocked` (topic
`events/bisync/delete_blocked`, issue #156), `root.blocked` and `root.resumed`
(topics `events/root/blocked` and `events/root/resumed`, issue #170: payload
`{ts,type,reason,detail}`, `reason` is `missing`, `marker_missing`,
`identity_mismatch` or `unreadable`).

Sample payload:
```json
{
  "ts": "2026-04-28T14:32:11Z",
  "type": "conflict.detected",
  "path": "Documents/notes.md",
  "local_mtime": "2026-04-28T14:32:00Z",
  "remote_mtime": "2026-04-28T14:31:45Z",
  "resolution": "newer_wins:local",
  "kept_old_as": "Documents/notes.md.old.3"
}
```

### 9.3 LWT

`homedrive/<host>/<user>/online` with `retain=true`, payload `online`/`offline`.
Set on `Connect()` with the LWT message `offline`. Publish `online` after
successful connect.

---

## 10. Minimal rclone import

Goal: avoid the ~50 rclone backends (binary 5 → 40 MB).

Backend allow-list (2026-12-04, #234; replaces "exactly 1 backend"): `drive` anywhere; `local` only in desktop code (`internal/desktop/`, `cmd/homedrive/mount*.go`), because rclone's VFS cache stores its data through it. Cost measured on linux/arm64 stripped: +262,144 B (+1.0%, 25,100,448 → 25,362,592 B). NAS mode never uses it at run time. Any other backend needs maintainer approval and a measured size.

```go
import (
    _ "github.com/rclone/rclone/backend/drive"   // single backend registered
    "github.com/rclone/rclone/fs"
    "github.com/rclone/rclone/fs/config/configfile"
    "github.com/rclone/rclone/fs/operations"
    "github.com/rclone/rclone/fs/sync"
)
```

Verify after build:
- The backend allow-list check in AGENTS.md ("CI invariants") → must print nothing. `crypt` is a transitive dependency of `drive` itself, so a raw `go tool nm` binary symbol count over-counts and is not used.
- `du -h homedrive` → reported, no limit (superseded 2026-11-15: the original < 25 MB target was replaced by "must run on a Raspberry Pi 3B+ alongside other workloads").
- Use `-trimpath -ldflags="-s -w"` in Makefile and CI.

API to wrap inside `internal/rcloneclient/`:

| Wrapper method | rclone call |
|---|---|
| `CopyFile(ctx, srcLocal, dstRemoteDir)` | `operations.CopyFile` |
| `DeleteFile(ctx, remotePath)` | `operations.DeleteFile` |
| `MoveFile(ctx, srcRemote, dstRemote)` | `operations.MoveFile` |
| `Stat(ctx, remotePath)` | `fs.NewObject` |
| `ListChanges(ctx, pageToken)` | direct Drive API via cast to `*drive.Fs` |
| `Quota(ctx)` | `fs.About` |

The client loads `rclone.conf` at startup, exposes OAuth health (refresh
token expiry → MQTT alert + `/healthz` 503).

When `dry_run=true`, the wrapper logs intended writes and returns success
without touching the remote. Dry-run mode also disables store writes so
subsequent runs replay the same plan unchanged.

---

## 11. Conflict resolution

### 11.1 Detection

A conflict exists when, on push or pull, the remote `mtime` or `md5` differs
from what the local journal expected.

Implementation: BoltDB journal indexed by path, storing for each synced
file `{local_mtime, remote_mtime, remote_md5, remote_id, last_synced_at, last_origin}`.

### 11.2 `newer_wins` algorithm

```
1. mtime(local) > mtime(remote):
     → upload local; the remote version is renamed remotely as "<path>.old.<N>"
2. mtime(remote) > mtime(local):
     → download remote; the local version is renamed locally as "<path>.old.<N>"
3. mtime equal but checksums differ:
     → log warning; default winner is local (configurable);
        the loser is preserved as ".old.<N>" on its own side
```

`<N>` is the smallest `N >= 1` for which `<path>.old.<N>` does not already
exist in the journal (not the incrementing-the-max behavior earlier drafts
of this doc described — every implementation has always used smallest-free-N,
so this corrects the doc to match). The `.old.<N>` is created **on the same
side as the loser**, never both.

If `<path>` already carries one or more `.old.<N>` suffixes itself (e.g. a
repeat conflict on `f.md.old.1`), the suffixes collapse onto the fully
stripped base instead of nesting a new one on top — `f.md.old.1` becomes
`f.md.old.2`, never `f.md.old.1.old.1`. This is the fix for issue #65
(`internal/oldsuffix.NextOldN`); see §11.5 for the one-time repair pass that
collapses chains that had already nested before this fix shipped.

Every conflict emits MQTT `conflict.detected` then `conflict.resolved`.

### 11.3 Audit log

Each operation (push, pull, conflict, delete, dir_rename, dry-run) appends a
JSONL line to `/var/log/homedrive/audit.jsonl`. Rotation handled by logrotate
(see §15.3).

### 11.4 Manual mode (future)

If `policy: manual`, conflicts are not auto-resolved; the file is locked in
the journal as `conflict_pending` and exposed via `/status` and a dedicated
MQTT event. CLI command `homedrive ctl conflict resolve <path>
[--keep-local|--keep-remote]` to be added in a later phase.

### 11.5 `.old.<N>` retention, GC, and chain repair (issue #65)

Without a bound, `.old.<N>` siblings accumulate forever on a file that
conflicts repeatedly. `conflict.retention` (see §4) caps this two ways:

- **Inline eviction**, right after a new loser's journal entry is written
  (both the pull path and bisync): `store.PruneOldSiblings` lists the base's
  `.old.*` siblings with one bounded prefix scan, keeps the `max_per_file`
  newest (by `last_synced_at`), and evicts the rest.
- **Periodic sweep**, piggybacked on the bisync tick (`sweep_interval`,
  default `24h`): `store.SweepOldFiles` walks the full journal once, groups
  direct siblings by base, and applies the same policy. This is what
  reclaims siblings that accumulated on a file that never conflicts again.

`max_per_file` defaults to `3`; `max_age` defaults to `0` (off), since
age-based eviction can delete a user's only surviving copy of a genuine edit
purely because time passed, with no compensating signal. There is no setting
that evicts the newest sibling.

**Deletion ordering is normative**: the file (or remote object) is removed
*before* its journal entry, never the reverse. This is what makes N-reuse
("smallest free N", §11.2) crash-safe — a crash between the two steps only
leaves an orphan journal entry (reserving an N a little longer than
necessary), never a file on disk with no journal record that a later
conflict's N-reuse could silently overwrite. Every eviction emits MQTT
`events/conflict.pruned` and, if audit logging is enabled, a `conflict_gc`
JSONL line.

**Chain repair.** Before the collapsing fix in §11.2, a repeat conflict on
an already-suffixed path nested a new suffix on top instead of collapsing
onto the base, producing unbounded chains like `f.md.old.1.old.1.old.1...`
(issue #65). Collapsing stops new chains from *growing*, but does nothing
for chains that had already nested before upgrading. `syncer.RepairChains`
(`internal/syncer/repair.go`) fixes existing corruption: driven by a fresh
local walk + remote listing (not the journal, since some pre-existing chain
links may never have gotten a journal entry), it renumbers every nested link
(depth ≥ 2 under the suffix matcher) onto its base's flat namespace,
deepest-first so shallower links never collide with a target the same pass
just created. A plain single-suffix path (depth 1) is left alone — it is
already correct output, not corruption — and a candidate whose fully
stripped base is not a real file on that side is skipped (a user's own file
that merely looks like a chain, e.g. `budget.old.2`, is never touched).
Content is never deleted, only renamed.

The repair pass runs once, automatically, on the first bisync pass after
upgrade (`conflict.repair_chains: true`, the default), gated by a journal
meta key (`old_chain_repair_v1`) so it does not re-scan every tick. It runs
*before* that pass's `diff()`, not by reusing `diff()`'s already-computed
state — renaming files mid-way through processing a diff snapshot computed
before the rename would let a stale, already-queued diff entry resurrect a
file the repair pass just moved (the same hazard the inline retention GC
above avoids by deferring eviction until after `syncDiffs` drains). It is
also exposed on demand, independent of the automatic gate, via
`POST /conflict/repair` (`?dry_run=1` to preview) and
`homedrive ctl conflict repair [--dry-run]`.

---

## 12. HTTP control endpoint

Listens on `127.0.0.1:6090` by default (loopback, no auth required — this
zero-config default is unchanged). `http.auth_token` (`internal/config`
`HTTPConfig.AuthToken`) configures a Bearer token that, when set, is
required on every request to every route below, regardless of bind
address, compared in constant time.

**Enforced (not just documented) since issue #53**: `internal/http.NewServer`
fails closed — it refuses to construct the server (returns
`ErrAuthTokenRequired`) if `http.listen` is bound to a non-loopback address
(anything other than `127.0.0.1`, `::1`, or `localhost`) while
`http.auth_token` is empty. Running an unauthenticated control endpoint
reachable off-host was judged the worse failure mode versus refusing to
start, so this is fail-closed rather than a warning. Loopback-only,
no-token setups (today's default) are unaffected.

| Route | Method | Description |
|---|---|---|
| `/status` | GET | JSON: state, queues, last syncs, quota, version |
| `/pause` | POST | pause watcher + workers |
| `/resume` | POST | resume |
| `/resync` | POST | force immediate bisync |
| `/reload` | POST | reload config (equivalent to `SIGHUP`) |
| `/conflict/repair` | POST | collapse pre-existing nested `.old.<N>` chains; `?dry_run=1` to preview (§11.5) |
| `/healthz` | GET | 200/503 based on OAuth + MQTT + disk |
| `/metrics` | GET | Prometheus exposition (reuse `myhome` stack) |

CLI sub-commands (`homedrive ctl status`, `homedrive ctl pause`, etc.) call
this endpoint over HTTP, reading `http.listen` and `http.auth_token` from
the same config file (`--config`) and sending
`Authorization: Bearer <token>` automatically when a token is configured.

Each call is bounded by an HTTP timeout, 10s by default
(`cmd/homedrive/ctl.go` `defaultCtlHTTPTimeout`). `--timeout` on the `ctl`
parent command overrides it for one call; `http.ctl_timeout`
(`HTTPConfig.CtlTimeout`) overrides the default for every `ctl` call when
`--timeout` isn't passed (precedence: flag, then config, then the 10s
default). This exists mainly for `ctl conflict repair` without
`--dry-run`, which does a live remote `RemoteFS.List` call that can
legitimately exceed 10s under Drive API slowness or rate-limiting
(issue #67, #69). A zero or negative value from either knob is treated as
*unset*, not as "no timeout" -- it falls through to the next precedence
level instead of leaving the request unbounded, since an interactive CLI
hanging forever against an unresponsive agent is a worse failure mode
than falling back to the 10s default.

Port 6090 is free per the documented port allocation in the repo README.

---

## 13. Logging

- `slog` standard library, JSON output by default.
- Reuse `hlog` from the repo for per-package named loggers if compatible
  with `slog`; otherwise call `slog` directly with a package attribute.
- Levels: `error`, `warn`, `info`, `debug`. Auto-`debug` when launched from
  VSCode (env `HOMEDRIVE_LOG=stderr` set in launch.json).
- Mandatory structured fields: `path`, `op`, `bytes`, `duration_ms`,
  `attempt`, `remote_id`, `origin` (`local|remote`).
- **Never** log file content.

---

## 14. Execution phases

Each phase = one PR, reviewed before the next. Issues created via
`gh issue create` with appropriate labels (`enhancement`, `core-architecture`,
`integrations`, `monitoring`).

### Phase 0 — Bootstrap (0.5d) [DONE]
- [x] Create `homedrive/` with the layout above.
- [x] Update `go.work`.
- [x] `go.mod` with `fsnotify`, `cobra`, YAML loader (match `myhome`'s loader),
  `paho.mqtt.golang`, `bbolt`, `doublestar`.
- [x] Skeleton `cmd/homedrive/main.go` with subcommands `run`, `ctl status`,
  `ctl pause`, `ctl resume`, `ctl resync`.
- [x] Global `--dry-run` flag wired through context and respected by the rclone
  wrapper.
- [x] Makefile target `make build-homedrive`, plus `test-linux` (OrbStack).
- [x] Initial README + this `PLAN.md`.
- Issue: `[homedrive] Bootstrap module`.

### Phase 1 — Watcher with rename pairer (1.5d) [DONE]
- [x] `internal/watcher/`: initial Walk, dynamic AddWatch on directory `Create`.
- [x] Per-path debouncer (configurable window).
- [x] **Directory rename pairer** (cookie-based, configurable window).
- [x] `doublestar` exclusion filters from config.
- [x] Inode/mtime guard — consult store before emitting (1s tolerance).
- [x] Outbound channel: `Event{Path, Op, At}` and `DirRename{From, To, At}`.
- [x] Unit tests:
  - [x] create, write, write x10 fast → debounced to 1 event.
  - [x] mv dir small (10 files) → 1 paired event, child events suppressed.
  - [x] mv dir large (5k files in tests) → 1 paired event, < 100ms latency.
  - [x] mv across mount points → fallback to delete+create.
  - [x] rapid double rename within window → both pairs handled.
  - [x] rename of dir containing only excluded files → 1 paired event.
- Issue: `[homedrive] Watcher fsnotify + rename pairer`.

### Phase 2 — Minimal rclone wrapper (1d) [DONE]
- [x] `internal/rcloneclient/`: selective backend import.
- [x] Methods: `CopyFile`, `DeleteFile`, `MoveFile`, `Stat`, `ListChanges`, `Quota`.
- [x] Honor `--dry-run`: log + return success without remote writes.
- [x] Binary size assertion in CI (< 25 MB).
- [x] Mock-friendly interface (`RemoteFS`).
- [x] `MemFS` in-memory thread-safe with injectable clock.
- [x] `FlakyFS` decorator injecting errors/latency/timeouts.
- [x] `DryRunFS` logging wrapper for --dry-run mode.
- Issue: `[homedrive] Wrapper rclone (minimal import)`.

### Phase 3 — Store + conflict resolution (1d) [DONE]
- [x] `internal/store/` with BoltDB, documented schema.
- [x] `newer_wins` algorithm with `.old.<N>`.
- [x] **Bulk path-prefix rewrite** for directory renames (single TX).
- [x] JSONL audit appender.
- [x] Unit tests covering all 3 cases of §11.2 + edge cases.
- Issue: `[homedrive] Store + conflict resolution`.

### Phase 4 — MQTT wrapper (0.5d) [DONE]
- [x] `internal/mqtt/`: paho wrapper per §8.
- [x] LWT, auto-reconnect, JSON publish, topic builder.
- [x] Unit tests with embedded broker (`mochi-mqtt/server`).
- [x] Future-extension interfaces documented (commented out).
- Issue: `[homedrive] MQTT wrapper`.

### Phase 5 — Push syncer (1d) [DONE]
- [x] Worker pool consuming the watcher queue.
- [x] Handles `Event` and `DirRename` events distinctly.
- [x] Exponential backoff retry.
- [x] Push/bisync coordination via `sync.RWMutex`.
- [x] End-to-end tests with mocked `RemoteFS`, including `mv dir` scenario
  asserting exactly 1 `MoveFile` call.
- Issue: `[homedrive] Push worker pool`.

### Phase 6 — Pull via Drive Changes API (1d) [DONE]
- [x] Polling `changes.list` with `pageToken` persisted in store.
- [x] Download + conflict resolution.
- [x] Tests with mock supplying simulated `Change` events.
- [x] 410 GONE handling (token reset).
- Issue: `[homedrive] Pull via Drive Changes API`.

### Phase 7 — Bisync safety net (0.5d) [DONE]
- [x] Configurable ticker (default 1h).
- [x] Global lock blocking push/pull during execution.
- Issue: `[homedrive] Periodic bisync safety net`.

### Phase 8 — HTTP control + metrics (0.5d) [DONE]
- [x] Standard `net/http` server.
- [x] Routes `/status /pause /resume /resync /reload /healthz /metrics`.
- [x] Prometheus exporter aligned with `myhome` pattern.
- [x] `httptest`-based unit tests.
- [x] CLI sub-commands wired to call the endpoint.
- Issue: `[homedrive] HTTP control endpoint`.

### Phase 9 — HA Discovery + state publisher (0.5d) [DONE]
- [x] HA discovery configs published with retain at startup + on `/reload`.
- [x] Periodic state publisher (uses `internal/mqtt/`).
- [x] Event publisher (incl. `dir_rename`).
- [x] `docs/home-assistant.md` with example automations.
- Issue: `[homedrive] HA Discovery + state/event publishing`.

### Phase 10 — Quota handling (0.5d) [DONE]
- [x] Periodic `Quota()` poll (every 5min). The monitor (`internal/quota`)
  has no loop of its own in the agent: `Agent.refreshQuota` (the status
  loop's 5-minute quota refresh, also behind `quota_used_pct`) hands each
  reading to `Monitor.Observe`, so Drive is asked once.
- [x] At `warn_pct`: MQTT `quota.warning` event.
- [x] At `stop_push_pct`: uploads paused through `syncer.QuotaGate` (the
  `quota.PushController`): the push syncer drops events with no remote call
  or journal change, and bisync leaves local-only, local-changed and conflict
  entries for a later pass. Pull, bisync downloads and deletions keep
  running. MQTT `quota.exhausted` event; `state` is `quota_blocked` in
  `GET /status` and the status document.
- [x] Resume pushes when quota drops below `stop_push_pct - 5%` (hysteresis).
  Dropped events are not replayed: the next bisync pass (hourly, or
  `ctl resync`) uploads them.
- [x] An upload Drive refuses with 403 `storageQuotaExceeded`
  (`rcloneclient.ErrQuotaExhausted`) is not retried and pauses pushes at
  once (`Monitor.NoteExhausted`), without waiting for the next reading.
  Pushes resume on the first reading below the hysteresis threshold.
- `quota.warn_pct` / `quota.stop_push_pct` default to 90 / 99 when unset;
  `dry_run` logs the transitions but never pauses.
- Issue: `[homedrive] Quota-aware push throttling` (wired in #337).

### Phase 11 — Packaging systemd + sysctl + logrotate (0.5d) [DONE]
- [x] `linux/homedrive@.service` templated.
- [x] `linux/homedrive.default` sample.
- [x] `linux/homedrive.logrotate` (weekly, keep 12).
- [x] `linux/99-homedrive-inotify.conf` (sysctl).
- [x] `linux/postinst.sh` applying sysctl + creating dirs.
- [x] Make targets `install-systemd` and `install-package`.
- Manual test on Pi.
- Issue: `[homedrive] systemd packaging + sysctl + logrotate`.

### Phase 12 — CI / GitHub Actions (0.5d) [DONE]
- [x] Dedicated workflow `.github/workflows/homedrive.yml`.
- [x] Build matrix `linux/amd64` + `linux/arm64` (QEMU).
- [x] `go test`, `golangci-lint`.
- [x] Coverage gate > 70%.
- [x] Binary size check in CI.
- [x] Updated `.goreleaser.yml`.
- [x] Updated `dependabot.yml` with grouping for rclone updates.
- Issue: `[homedrive] CI GitHub Actions`.

### Phase 13 — Docs + 0.1.0 release (0.5d) [DONE]
- [x] Final README, `docs/architecture.md`, `docs/conflict-resolution.md`,
  `docs/directory-rename.md`, `docs/dev-environment.md`,
  `docs/home-assistant.md`, `docs/manual-validation.md`.
- [x] Update root `RELEASE_NOTES.md`.
- [x] Tag `homedrive/v0.1.0`.

**Estimated total: ~10 person-days, atomic 0.5–1.5 day PRs.**

### Phase 14 — Wire the full sync engine into `main` (issue #49) [DONE]

Post-v0.1.0 audit (umbrella issue #47) found that despite Phases 4-9 above
being marked `[DONE]`, `cmd/homedrive/main.go` only ever constructed and
started the Changes-API puller: the watcher, push syncer, bisync ticker,
real MQTT publisher, and HTTP control server existed as tested packages
but were never instantiated together in `main`, and the `ctl` sub-commands
were no-op log lines. In production this left `homedrive@fix.service`
running an inert 30s pull-tick loop with zero push, zero MQTT, zero HTTP
control.

- [x] `cmd/homedrive/agent.go` / `agent_run.go` / `agent_control.go`: new
  `Agent` type builds and runs the watcher, push syncer worker pool, pull
  loop, bisync ticker, real MQTT publisher (when `mqtt.enabled`), and HTTP
  control server from one process, per §3.2.
- [x] `ctl status/pause/resume/resync` now make real HTTP calls
  (`cmd/homedrive/ctl.go`) against the running agent instead of logging a
  stub line.
- [x] Graceful shutdown: SIGTERM/SIGINT drains in-flight watcher → push
  syncer work before closing the Bolt journal; SIGHUP reloads config
  (log level + status-reported `dry_run`) without restarting the process.
- [x] Two correctness bugs found and fixed while wiring, both pre-dating
  this issue:
  - `internal/syncer/bisync_ops.go`'s remote-to-local paths wrote an
    **empty placeholder file** instead of calling `RemoteFS.DownloadFile`
    (the method the Changes-API puller already used). Left as-is, the
    first real hourly bisync run would have silently truncated any
    remote-only file to 0 bytes. Fixed by calling `DownloadFile`; the
    existing `TestBisync_DetectsDrift_RemoteOnlyPulls` and
    `TestBisync_ConflictRemoteWins` tests now assert real content, not
    just file existence.
  - `syncer.Puller` never coordinated with the bisync `sync.RWMutex`
    described in §7.2 ("blocking push/pull workers during execution").
    Rather than changing the tested `Puller`/`Bisync` internals, the new
    pull loop in `agent_run.go` (`pollOnceGuarded`) takes `bisyncMu.RLock()`
    around each Changes-API poll cycle at the wiring layer, achieving the
    same guarantee without touching `internal/syncer`.
- [x] `cmd/homedrive/adapters.go` gained a local `remoteFS` interface
  (the union of what `rcloneSyncerAdapter` and `Agent.Status`/`Healthz`
  need) so the whole wiring layer can be exercised in tests against a
  fake remote instead of a real rclone/Drive connection, per
  `homedrive-test-mocks`.
- [x] Known, not fixed here (tracked separately): the production binary
  currently links 2 rclone backends (`drive` + a transitively-pulled
  `crypt`), not the 1 required by the binary-size/backend-count
  invariant. Not introduced by this phase; see issue #51.
- Issue: `[homedrive] Wire the full sync engine into cmd/homedrive/main.go` (#49).

### Phase 15 — Real Drive Changes API pull (issue #50) [DONE]

Phase 6 was marked `[DONE]` but `rcloneclient.RcloneFS.GetStartPageToken`/
`ListChanges` were a stub: `GetStartPageToken` returned the literal
sentinel `"initial_sync"`, and `ListChanges` did one real full walk on
first call, then returned an empty change set forever. Combined with
Phase 14's wiring, this meant the deployed `homedrive@fix.service` polled
a no-op every 30s after its first sync (found by the #47 umbrella audit).

- [x] `internal/rcloneclient/driveapi.go`, `rootid.go`: real
  `changes.getStartPageToken` / `changes.list` calls against a low-level
  `google.golang.org/api/drive/v3` client, authenticated by reusing the
  OAuth2 token (and, when present, `client_id`/`client_secret`) rclone
  already stores in `rclone.conf` for the remote -- no second credential
  path. `operations`/`fs` (the allow-listed rclone packages) don't expose
  `changes.list`, and rclone's own `*drive.Fs.ChangeNotify` is a fire-
  and-forget internal-token callback that can't round-trip an
  externally-persisted page token, so this wraps the low-level client
  directly per the `homedrive-rclone-import` skill.
- [x] `GetStartPageToken` returns a real Drive page token prefixed with an
  `initial_sync:` marker consumed by the very next `ListChanges` call (in
  the same poll cycle) to trigger one full recursive walk -- `changes.list`
  only ever reports changes *after* a start token, never pre-existing
  files, so the full-walk step from the old stub is still required and is
  preserved, just re-triggered off the marker instead of a fixed sentinel.
  A crash between the two calls simply redoes the full walk on restart
  (safe, idempotent); a clean poll cycle immediately overwrites the
  marker with a real, unprefixed token in the Bolt store, so restarts
  resume incremental polling rather than re-walking.
- [x] Drive's Changes API reports changes by file ID and parent ID, not by
  path. An in-memory `idPathCache` (seeded during the full walk, kept warm
  by subsequent changes) resolves changed files' paths from their parent
  ID; the sync root's own Drive ID is resolved once via `rootid.go` so
  top-level changes resolve too. A change whose parent isn't yet cached
  (e.g. a brand-new top-level folder created between polls) is logged and
  skipped rather than guessed -- the hourly bisync safety net (§7.2)
  reconciles it on its next pass.
- [x] HTTP 410 from `changes.list` is wrapped as `rcloneclient.ErrGone` and
  translated to `syncer.ErrGone` by `cmd/homedrive/adapters.go`'s
  `rcloneSyncerAdapter.ListChanges`, so `syncer.Puller.fetchChanges`'s
  existing `errors.Is(err, ErrGone)` handling (token reset + MQTT warning,
  unchanged from Phase 6) fires against a real Drive response.
- [x] `watcher.exclude` doublestar patterns are now applied on the pull
  side too, via a `matchesExclude` helper in `internal/rcloneclient/filter.go`
  (kept as one function so issue #54's push/pull filter-parity work can
  extend it without duplicating). Superseded by Phase 16: that helper and
  its push-side twin in `internal/watcher/filter.go` turned out to be two
  independent copies of the same logic, consolidated into
  `internal/pathfilter`.
- [x] Tests use `httptest.Server` + `option.WithEndpoint` to fake the Drive
  REST API (never the real Google Drive API), plus hand-rolled
  `rclonefs.Fs`/`Object`/`Directory` fakes for the full-walk path.
  `internal/rcloneclient` coverage: 79.3%.
- Issue: `[homedrive] Implement real Google Drive Changes API pull` (#50).

### Phase 16 — Filter parity: consolidate exclude matcher + rclone migration doc (issue #54) [DONE]

Umbrella audit #47 noted that `watcher.exclude` was originally applied only
on the push side. Phase 15 (#50) already closed that functional gap by
adding pull-side filtering, but code inspection for #54 found the fix had
been done by copy-pasting the same three-tier doublestar matching logic
into `internal/rcloneclient/filter.go` (`matchesExclude`) instead of
sharing `internal/watcher/filter.go`'s existing `filter.excluded` --
two independent copies of one algorithm that could silently drift apart.

- [x] New `internal/pathfilter` package: one exported `Excluded(patterns
  []string, relPath string) bool`, preserving the exact three-tier
  semantics (direct match, trailing-slash directory match, `/**`-suffix
  bare-directory match) both prior copies implemented. `internal/watcher`
  and `internal/rcloneclient` are siblings under `internal/`, so a third,
  lower-level package avoids a circular import between them.
- [x] `internal/watcher/filter.go`'s `filter.excluded` now computes the
  root-relative path (its own responsibility) and delegates matching to
  `pathfilter.Excluded`; `internal/rcloneclient/filter.go` and its
  `matchesExclude` wrapper were deleted outright, with
  `RcloneFS.excluded` calling `pathfilter.Excluded` directly. No behavior
  change: existing tests in both packages pass unmodified except for the
  import/call-site update.
- [x] Verified (not assumed) that pull-side exclusion already prevented a
  remote-only excluded file from being pulled, via the pre-existing
  `TestFullWalkThenResume_ExcludesPatterns` and
  `TestPollChanges_ExcludedPathSkipped`; added
  `TestListChanges_RemoteOnlyExcludedFileNotPulled` to exercise the exact
  public `RcloneFS.ListChanges` entrypoint `syncer.Puller` calls in
  production, confirming an excluded remote-only file never appears in
  the `Changes` handed back (and therefore is never downloaded).
- [x] `homedrive/docs/migrating-rclone-filters.md`: exclude-only model,
  a translation table for common rclone `--filter`/`--exclude` patterns,
  and an explicit callout that homedrive has **no include/allow-list
  filtering** -- flagged as a known gap, not built here. Linked from
  `homedrive/README.md`'s features table and documentation index.
- [x] Coverage on touched packages: `internal/pathfilter` 84.6%,
  `internal/watcher` 86.7%, `internal/rcloneclient` 79.3%.
- Issue: `[homedrive] Filter parity: honor excludes on pull path + rclone
  migration doc` (#54).

### Phase 17 — Status v2: status topic, persistent counters (issue #141) [DONE]
- [x] `internal/stats` tracker: 5-minute buckets in Bolt, 1h/24h/7d windows,
  flushed per tick and on shutdown, restart-surviving.
- [x] `syncer.Recorder` hook: one `Outcome` per final result (after retries) in
  push, pull and bisync.
- [x] `internal/mqtt` status publisher wired in `cmd/homedrive` (it never was).
- [x] Fixes: zeroed `bytes_*_24h`/`conflicts_24h` in `/status`, push event
  `ts` now UTC `Z`, `last_push`/`last_pull` advance on success only.
- [x] MQTT reconnect gap capped at 2 min (paho defaults to 10 min).
- [ ] #142: auth observer, non-fatal MQTT connect, `state:"error"` on failed start.

### Desktop mode (D0-D5)

Design: [`docs/design/desktop-mode.md`](docs/design/desktop-mode.md) (accepted,
option O1, epic #147). Each phase is one PR. Desktop mode is `homedrive mount`,
beside NAS mode's `homedrive run`, in the same binary.

- [x] D0: supported session-bound `rclone mount` user unit + docs (#175).
- [x] D1: `homedrive mount` skeleton on rclone vfs + mount2: `desktop.yaml`,
  XDG paths, start-up checks, token-file lock shared with NAS mode,
  flush-then-unmount, `Type=notify`, allow-list CI grep, NAS-mode footprint
  recorded (design section 7) (#176).
  - [x] End-to-end mount (write, flush, unmount) verified on a real FUSE
    host: `TestRcloneMounter_FUSE` (local backend, no Drive) passes on
    fuse3 3.18.2 (Ubuntu 26.04) when run from an unconfined process. The
    earlier "file descriptor 3 is not a socket" failure was AppArmor, not
    go-fuse or fuse3: a snap-confined parent (the snap `go` running
    `go test`) is refused by the enforcing `fusermount3` profile. The test
    skips with that cause there and the mount error carries a hint; see
    `homedrive/docs/dev-environment.md` and #184. Not verified against a
    real Drive remote.
- [x] D2: `GuardFs` + bounded timeouts (#177, epic #252). `boundedFs` gives
  every remote call a deadline and a breaker (`EIO` within `remote.call_timeout`,
  5 s by default), `drive.reachable` in `/v1/mount`, `IssueTable` in
  `/v1/status`, the change-feed tee, and the `.Trash-*` guard at the mount
  root. Verified with fakes and rclone's real VFS over a hanging fake Drive;
  not measured against real Drive (design `docs/design/desktop-guardfs.md`
  section 10, M1).
- [ ] D3: session unit, suspend/resume (#178).
- [x] D4: conflicts (#179, epic #243). `GuardFs` detects a remote change
    since the local edit started and applies `newer_wins` with the loser kept
    as `<path>.old.<N>` on Drive; events and audit line per conflict; verified
    under a real rclone VFS over a local-backend remote (no live Drive, no
    FUSE mount), see `docs/design/desktop-conflicts.md` section 14.
- [ ] D5: pinning + observability (#180).

---

## 15. Packaging

### 15.1 `linux/homedrive@.service`

Source of truth is the file at `homedrive/linux/homedrive@.service`; kept in
sync here for reference:

```ini
[Unit]
Description=homedrive sync agent for %i
Documentation=https://github.com/asnowfix/home-drive/blob/main/homedrive/README.md
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
User=%i
Group=%i
EnvironmentFile=/etc/default/homedrive
EnvironmentFile=-/etc/default/homedrive.%i
ExecCondition=/bin/sh -c 'test -f $(getent passwd %i | cut -d: -f6)/.config/homedrive/config.yaml'
ExecStart=/usr/bin/homedrive run
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
RestartSec=60
StateDirectory=homedrive/%i
LogsDirectory=homedrive/%i

# hardening
ProtectSystem=strict
ProtectHome=read-only
PrivateTmp=true
NoNewPrivileges=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true

LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
```

`ExecStart` intentionally omits `--config`: the binary resolves the per-user
config path itself via `defaultConfigPath()` (§4.2), which avoids the `%h`
systemd specifier issue (it resolves to `/root` in system units regardless
of `User=`). `ExecCondition` gates startup on that same path so the unit
fails fast with a clear reason if the user hasn't created their config yet,
instead of crash-looping.

`StartLimitIntervalSec=0` (in `[Unit]`, not `[Service]` -- that's where
`StartLimit*=` has lived since systemd 230) disables systemd's start-limit
trip entirely, and `RestartSec=60` (up from 10s) keeps a crash-looping
agent -- e.g. a bad Drive credential, which fails in under a second -- from
hammering Drive's OAuth endpoint. Before this, the unit's default 10s/5
start-limit would trip and leave it permanently `inactive (dead)` while
still `enabled`, requiring a human `systemctl restart` even after the
underlying fault was fixed (#88). The trade-off is that ordinary transient
crashes also now take up to 60s to recover instead of 10s; acceptable
because local disk stays the source of truth regardless of restart
latency (§3).

### 15.2 `linux/99-homedrive-inotify.conf`

```
fs.inotify.max_user_watches=524288
fs.inotify.max_user_instances=512
```

### 15.3 `linux/homedrive.logrotate`

```
/var/log/homedrive/audit.jsonl {
    weekly
    rotate 12
    compress
    delaycompress
    missingok
    notifempty
    create 0640 homedrive homedrive
    sharedscripts
    postrotate
        systemctl reload 'homedrive@*.service' > /dev/null 2>&1 || true
    endscript
}
```

### 15.4 `linux/postinst.sh`

No `/etc/homedrive` directory is created -- config is per-user and created by
each user themselves (or by the operator on their behalf) at
`~/.config/homedrive/config.yaml`; state/log directories are created by
systemd itself via `StateDirectory=`/`LogsDirectory=` in the unit (§15.1).

```sh
#!/bin/sh
set -e
# Per-user config lives at ~/.config/homedrive/config.yaml.
# Per-user state/log dirs are created by systemd at service start
# via StateDirectory=homedrive/%i and LogsDirectory=homedrive/%i.
# Apply inotify sysctl (file already placed by the package).
sysctl --system
systemctl daemon-reload
```

---

## 16. Testing strategy

### 16.1 Pyramid

```
        ┌──────────────┐
        │  e2e (1-2)   │  manual on test Pi (checklist documented)
        ├──────────────┤
        │  integration │  syncer + watcher + mock RemoteFS
        ├──────────────┤
        │   unit       │  per package, table-driven
        └──────────────┘
```

### 16.2 Drive backend mock

Define an interface in `internal/rcloneclient/`:

```go
type RemoteFS interface {
    CopyFile(ctx context.Context, src, dstDir string) (RemoteObject, error)
    DeleteFile(ctx context.Context, path string) error
    MoveFile(ctx context.Context, src, dst string) error
    Stat(ctx context.Context, path string) (RemoteObject, error)
    ListChanges(ctx context.Context, pageToken string) (Changes, error)
    Quota(ctx context.Context) (Quota, error)
}
```

Implementations:
- `RcloneFS` — production, wraps `rclone/operations`.
- `MemFS` — in-memory thread-safe with injectable clock.
- `FlakyFS` — decorator injecting errors / latency / timeouts.

### 16.3 Priority test scenarios

- **Watcher**: 50k files created in burst → no missed events; debouncer
  coalesces to 1 event per path.
- **Directory rename**: `mv dir_5k other_dir` → exactly 1 `DirRename` event,
  exactly 1 `MoveFile` Drive call, exactly 1 Bolt TX. Latency < 100ms.
- **Syncer**: 1000 files modified concurrently → all synced, retries OK.
- **Conflicts**: every case in §11.2.
- **Pull Changes API**: pageToken persisted across daemon restarts.
- **Bisync coordination**: push during bisync → blocked, resumed after.
- **Offline/online**: `FlakyFS` simulating 5min network outage → clean
  resumption, queue drained, audit log consistent.
- **OAuth refresh**: expired token → metric published, retry after refresh.
- **Crash recovery**: `kill -9` mid-upload → restart consistent.
- **Quota full**: simulate quota exhaustion → push pauses, pull continues,
  MQTT alert emitted, recovery on hysteresis.
- **Dry-run**: every operation logged as "would do X", store unchanged,
  remote unchanged.
- **MQTT wrapper**: LWT delivered when broker is killed mid-session
  (verified with embedded `mochi-mqtt/server`).

### 16.4 No tests against real Drive API

Confirmed. Integration tests use `MemFS` / `FlakyFS`. Manual e2e validation
on the production Pi is documented in `docs/manual-validation.md`.

---

## 17. CI / GitHub Actions

### 17.1 `.github/workflows/homedrive.yml`

```yaml
name: homedrive

on:
  push:
    paths: [ "homedrive/**", "go.work", "go.work.sum" ]
  pull_request:
    paths: [ "homedrive/**" ]

jobs:
  test:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        goarch: [amd64, arm64]
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with: { go-version: 'stable' }
      - uses: docker/setup-qemu-action@v3
        if: matrix.goarch == 'arm64'
      - name: Build
        env: { GOARCH: "${{ matrix.goarch }}" }
        run: go build -trimpath -ldflags="-s -w" -o homedrive ./homedrive/cmd/homedrive
      - name: Verify binary size
        run: test $(stat -c%s homedrive) -lt 26214400
      - name: Verify rclone backends
        run: |
          # crypt is a transitive dependency of drive itself, so a raw
          # go tool nm binary symbol count over-counts; verify at the
          # source-import level instead -- only drive may be imported.
          imports=$(grep -rn '"github.com/rclone/rclone/backend/' homedrive/ --include='*.go' \
            | grep -v '_test.go' | grep -v 'rclone/backend/drive' || true)
          test -z "$imports" || (echo "found non-drive rclone backend imports:" && echo "$imports" && exit 1)
      - name: Test
        if: matrix.goarch == 'amd64'
        run: go test -race -coverprofile=coverage.out ./homedrive/...
      - name: Lint
        if: matrix.goarch == 'amd64'
        uses: golangci/golangci-lint-action@v6
        with: { working-directory: homedrive }
      - name: Coverage gate
        if: matrix.goarch == 'amd64'
        run: |
          pct=$(go tool cover -func=coverage.out | tail -1 | awk '{print $3}' | tr -d %)
          awk -v p=$pct 'BEGIN { exit (p < 70) }'
```

### 17.2 Dependabot

Add a group in `.github/dependabot.yml` for `gomod` to bundle rclone-related
updates so they can be reviewed monthly as a single PR.

### 17.3 goreleaser

```yaml
builds:
  - id: homedrive
    main: ./homedrive/cmd/homedrive
    binary: homedrive
    goos: [linux]
    goarch: [amd64, arm64]
    flags: [-trimpath]
    ldflags: [-s, -w, -X main.version={{.Version}}]
```

Add nfpm packaging directives so `postinst.sh`, sysctl, and logrotate files
land in the right place automatically.

---

## 18. Claude Code skills to create in `.claude/skills/`

All 8 skills were created during Phase 0 planning and now live in
`.claude/skills/`: `homedrive-conventions`, `homedrive-rclone-import`,
`homedrive-mqtt-wrapper`, `homedrive-watcher-rename`, `homedrive-test-mocks`,
`homedrive-systemd`, `homedrive-conflict-resolution`, `homedrive-issue`. See
each skill's `SKILL.md` for its trigger and content. The phase-by-phase
implementation agent is `.claude/agents/homedrive-implementer.md`.

---

## 19. Development environment (macOS host → Linux target)

`homedrive` is Linux-specific (inotify, systemd, FUSE potentially) but
development happens on a macOS workstation. fsnotify on macOS uses **FSEvents**
(coalesces aggressively, different semantics) while on Linux it uses
**inotify** (per-event, supports rename cookies). Watcher tests **must** run
on Linux to validate real behavior.

### 19.1 Recommended stack

1. **Editor**: VS Code on macOS, as today.
2. **Linux runtime for tests**: OrbStack Ubuntu 24.04 VM (free for personal
   use, near-zero overhead on Apple Silicon).
3. **CI**: GitHub Actions for cross-platform validation (already in plan §17).
4. **Pi**: final manual e2e per `docs/manual-validation.md`.

### 19.2 OrbStack setup

```bash
brew install orbstack
orb create ubuntu-24.04 dev
# Repo is auto-mounted at the same path inside the VM.
orb run -m dev -- bash -c 'cd ~/code/home-automation && go test ./homedrive/...'
```

### 19.3 Cross-compilation from macOS

```bash
GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" \
  -o dist/homedrive-arm64 ./homedrive/cmd/homedrive

# Deploy to Pi for manual testing
scp dist/homedrive-arm64 fix@nas.local:/tmp/
ssh fix@nas.local 'sudo install /tmp/homedrive-arm64 /usr/local/bin/homedrive'
```

### 19.4 Makefile targets

```make
build-mac:
	go build -o dist/homedrive ./homedrive/cmd/homedrive

build-arm64:
	GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" \
	  -o dist/homedrive-arm64 ./homedrive/cmd/homedrive

build-amd64:
	GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
	  -o dist/homedrive-amd64 ./homedrive/cmd/homedrive

test-linux:
	orb run -m dev -- go test -race ./homedrive/...

test-pi:
	ssh fix@nas.local 'cd /tmp/homedrive-test && go test ./...'

deploy-pi: build-arm64
	scp dist/homedrive-arm64 fix@nas.local:/tmp/homedrive
	ssh fix@nas.local 'sudo install /tmp/homedrive /usr/local/bin/'
	ssh fix@nas.local 'sudo systemctl restart homedrive@fix.service'
```

### 19.5 Build tag protection for Linux-only code

For files that use Linux-specific syscalls (inotify constants, etc.):

```go
//go:build linux

package watcher
```

For tests that must skip on macOS:

```go
func TestRenamePairer(t *testing.T) {
    if runtime.GOOS != "linux" {
        t.Skip("rename pairer requires Linux inotify cookies")
    }
    // ...
}
```

### 19.6 VS Code configuration

`.vscode/settings.json` recommendation:

```json
{
  "go.testEnvVars": { "HOMEDRIVE_LOG": "stderr" },
  "go.testFlags": ["-v", "-race"],
  "go.toolsEnvVars": { "GOOS": "linux", "GOARCH": "arm64" },
  "gopls": { "build.env": { "GOOS": "linux" } }
}
```

This makes gopls type-check the Linux build (catches macOS-only code paths
at edit time).

Document all of the above in `docs/dev-environment.md`.

---

## 20. Risks & mitigations

| Risk | Mitigation |
|---|---|
| OAuth refresh token expired | MQTT metric + error log + healthz 503 |
| inotify saturation (`max_user_watches`) | Set at install via sysctl; log if `EMFILE` |
| Push/pull loop (re-upload after pull) | Track every op in store; ignore watcher event whose mtime matches last sync |
| Massive folder rename | Cookie-paired detection, single Drive call (§6) |
| Crash mid-upload | Bolt journal + rclone idempotency for resumption |
| Drive quota full | Stop pushes only, keep pulls running, MQTT alert |
| System clock drift | Use mtimes returned by each side; never use local clock as reference |
| Google native files (Docs/Sheets/Slides) | Skip + warn (out of scope v0.1) |
| Symlinks | Document behavior: follow files, skip directory symlinks |
| Footprint regression | Must run on a Raspberry Pi 3B+ alongside other workloads; CI reports binary size and gates on the rclone backend allow-list (#234) |
| macOS dev → Linux runtime divergence | OrbStack VM for tests, GOOS=linux gopls, build tags |
| Future cross-device sync collision | Reserved MQTT namespaces documented in §8.3 |
