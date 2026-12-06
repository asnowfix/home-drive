# HomeDrive Nautilus extension

Emblems, a status column and a pin/unpin menu for the desktop-mode mount
(issue #153, design `homedrive/docs/design/nautilus-extension.md`). It talks
only to the agent's control socket and never touches the filesystem under the
mount.

| Path | Role |
|---|---|
| `homedrive_nautilus.py` | The only file that goes in the nautilus-python extension directory. Provider logic, and the `gi` provider class behind a guarded import. |
| `lib/hd_base.py` | Path scoping, discovery file, Unix-socket HTTP client, `.old.<N>` rule. |
| `lib/hd_model.py` | Model (states, live files, copies) and the emblem and column table. |
| `lib/hd_engine.py` | Worker threads, batching, change watcher, agent lifecycle. |
| `lib/hd_post.py` | Main-loop delivery (`Poster`), `notify-send` (`Notifier`), refusal text. |
| `icons/` | The seven `emblem-homedrive-*.svg` emblems (hicolor `scalable/emblems`). |
| `tests/` | stdlib `unittest` against a fake agent. |

nautilus-python imports every `.py` in the extension directory, so `lib/`
must be installed elsewhere (`/usr/share/homedrive/nautilus`, or any
directory named by `HOMEDRIVE_NAUTILUS_LIB`). In a source checkout the
extension finds `lib/` next to itself.

Run the tests (no Nautilus, no `gi`, no agent needed):

```bash
python3 -I -m unittest discover -s homedrive/nautilus/tests
```

Environment: `HOMEDRIVE_RUNTIME_DIR` overrides the runtime directory,
`HOMEDRIVE_NAUTILUS_DEBUG=1` logs paths. Worker results reach the main loop through a
`GLib.timeout_add` drain every 250 ms. The drain also lets the worker threads run at all: inside
Nautilus the main thread holds the GIL while it idles, and `GLib.idle_add` from a worker left them
stalled (#236).

The `.old.<N>` rule is ported from `internal/oldsuffix`; both ports run
`internal/oldsuffix/testdata/cases.json`.

Packaging, user install and the manual test checklist: `homedrive/docs/nautilus.md`.
