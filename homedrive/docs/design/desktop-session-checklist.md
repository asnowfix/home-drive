# Desktop mode D3: live checklist (logout, suspend/resume, freezer)

Body of child D3.3 of #178. Design: `homedrive/docs/design/desktop-session.md`
(the decision rule for suspend is in its section 6.7). Linked from
`homedrive/docs/desktop-mount.md`.

**Who and when.** Only the maintainer runs this, physically at the desktop
and inside a GNOME session. It needs D2, D4, D3.1 and D3.2 merged on the
campaign branch. No agent runs it, because it enables a unit and logs the
session out. Budget about 2 hours: three logouts and six suspends. **Save your
work first.** A failed suspend can, in the worst case, need a hard power-off.

## Decide before starting (open for the maintainer)

1. **Scratch Drive folder.** The default is `gdrive:homedrive-d3-test`. It must
   be outside the dev instance's `remote` (checked in S2) and outside every
   remote the NAS agent syncs. If the NAS syncs the Drive root (#146), it
   pulls about 1 GiB of fixtures and may create `.old.<N>` copies. The final
   `rclone purge` deletes them on Drive, and the NAS propagates the deletion.
   Pick another folder if that is not acceptable.
2. **Token for the test instance.** The default is a copy of the desktop token
   (S4). The alternative is a fresh token from
   `rclone config --config ~/hd-d3-test/rclone.conf` (browser flow), so that no
   live token is copied.
3. **How test H cuts the network.** The default, `nmcli networking off`, takes
   the **whole host** offline for a few minutes. The dev NAS-mode instance then
   logs Drive errors and retries; none of its data is touched. The alternative
   is the trial's method:
   - run a throwaway local CONNECT proxy;
   - add `Environment=HTTPS_PROXY=http://127.0.0.1:<port>` to the test unit;
   - kill the proxy to cut only the test instance.

   It is more precise but needs a small proxy script.

## Isolation rules

- Everything belongs to the test instance `hd-d3`: its own binary,
  `desktop.yaml`, token copy, mount point, state, cache and runtime dir, plus
  the scratch Drive folder.
- The test unit is `hd-d3-test.service`, a copy of the shipped unit in which
  only `Description=` and `ExecStart=` differ. It lives in
  `~/.config/systemd/user/` and is removed at the end.
- Never touch:
  - `homedrive.service` (the dev instance), its `local_root`, state or token;
  - a real `homedrive-desktop*.service`;
  - `~/HomeDrive`.
- While the test unit is frozen (test G4), nothing else may touch `$MP`: no
  Files window, and no Tab completion in that path.
- Do not open `$MP` in Files before test H. Files lists subfolders and sniffs
  file contents, which would cache the probes.

## Setup

```bash
# S1. Variables; reload after every login with: . ~/hd-d3-test/env.sh
mkdir -p ~/hd-d3-test && cat > ~/hd-d3-test/env.sh <<'EOF'
export T="$HOME/hd-d3-test"
export RT="$XDG_RUNTIME_DIR/hd-d3"
export MP="$T/mnt"
export R=gdrive:homedrive-d3-test
ctl() { "$T/homedrive" ctl desktop --runtime-dir "$RT" "$@"; }
rc()  { rclone --config "$T/cli.conf" "$@"; }
j()   { journalctl --user -u hd-d3-test.service -o short-precise --no-pager --since "$1"; }
k()   { journalctl -k -b -o short-precise --no-pager --since "$1" | grep -iE 'PM: suspend (entry|exit)|freez|refusing'; }
EOF
. ~/hd-d3-test/env.sh

# S2. Preconditions (stop if one fails) and baseline
[ "$(loginctl show-user "$USER" -p Linger --value)" = yes ] || echo "ABORT: Linger must be yes (tests A and C rely on it)"
[ "$(systemctl --user is-active graphical-session.target)" = active ] || echo "ABORT: run inside the GNOME session"
grep -nE '^\s*remote:' ~/.config/homedrive/config.yaml   # the dev instance's remote: $R must not be inside it, nor it inside $R
{ date -Is; uname -r; systemd --version | head -1
  systemctl --user list-units 'homedrive*' --all --no-pager
  systemctl --user show homedrive.service -p ActiveEnterTimestamp -p NRestarts -p MainPID
  findmnt -rn -t fuse.rclone
  cat /sys/power/mem_sleep
  systemctl show systemd-suspend.service -p Environment
  systemctl cat systemd-suspend.service | grep -i freeze
} > "$T/before.txt" 2>&1; cp "$T/before.txt" ~/hd-d3-before.txt; cat "$T/before.txt"

# S3. Directories (runtime dir 0700; socket path < 108 bytes)
mkdir -p "$T"/{src,state,cache} && install -d -m 0700 "$RT"
echo -n "$RT/control.sock" | wc -c

# S4. Own token copies: one for the agent, one for the rclone CLI (never two processes on one file)
cp ~/.config/homedrive/rclone.conf "$T/rclone.conf"   # or a fresh token, see "Decide before starting" 2
cp "$T/rclone.conf" "$T/cli.conf"; chmod 600 "$T/rclone.conf" "$T/cli.conf"
rc listremotes                                         # expect: gdrive:

# S5. Fixtures. r1-r3 (200 MiB) and r4.txt are read only in test G; offline-probe.txt and probe-dir/ only in test H
for i in 1 2 3; do head -c 200M /dev/urandom > "$T/src/r$i.bin"; done
echo r4 > "$T/src/r4.txt"
head -c 300M /dev/urandom > "$T/src/big-logout.bin"
echo small > "$T/src/small.txt"; echo u1 > "$T/src/u1.txt"
echo probe > "$T/src/offline-probe.txt"; mkdir -p "$T/src/probe-dir"; echo inner > "$T/src/probe-dir/inner.txt"
(cd "$T/src" && md5sum r*.bin big-logout.bin small.txt) > "$T/src.md5"
rc copy "$T/src" "$R" --exclude big-logout.bin
rc lsf -R "$R"

# S6. Test config
cat > "$T/desktop.yaml" <<EOF
remote: "$R"
mount_point: $MP
token_file: $T/rclone.conf
state_dir: $T/state
runtime_dir: $RT
cache:
  dir: $T/cache
  max_size: 2GiB
EOF

# S7. Binary from the branch under test
cd <path to a checkout of the branch under test>
go build -o "$T/homedrive" ./homedrive/cmd/homedrive && "$T/homedrive" --version

# S8. Test unit = shipped unit, only Description and ExecStart changed (same checkout)
cd <path to a checkout of the branch under test>
mkdir -p ~/.config/systemd/user
sed -e 's|^Description=.*|Description=homedrive D3 live test (temporary)|' \
    -e "s|^ExecStart=.*|ExecStart=$T/homedrive mount --config $T/desktop.yaml|" \
    homedrive/linux/homedrive-desktop.service > ~/.config/systemd/user/hd-d3-test.service
diff homedrive/linux/homedrive-desktop.service ~/.config/systemd/user/hd-d3-test.service  # expect 2 changed lines

# S9. Enable (to test the start at login) and start
systemctl --user daemon-reload
systemctl --user enable --now hd-d3-test.service
systemctl --user status hd-d3-test.service --no-pager   # expect active (running)
findmnt -rn -M "$MP"                                    # expect fuse.rclone
ctl mount                                               # expect state mounted
ls "$MP"                                                # root only; never list probe-dir
systemd-cgls --user-unit hd-d3-test.service --no-pager  # record: only the homedrive process
cat "$MP/small.txt"                                     # caches small.txt
```

## Tests

At the start of each test, run `date -Is > "$T/<X>.t0"`; read the journals
afterwards with `j "$(cat "$T/<X>.t0")"` and `k "$(cat "$T/<X>.t0")"`. A stop
lasts from the `Stopping hd-d3-test.service` line to `Deactivated
successfully`. A suspend **slept** when the kernel's `PM: suspend entry` and
`PM: suspend exit` lines are as far apart as the time you waited.

**A. Logout, idle mount.**

1. `date -Is > "$T/A.t0"`, then log out from the GNOME menu.
2. At the login screen, press Ctrl+Alt+F3 and log in on the text console, then
   run `. ~/hd-d3-test/env.sh`. Expect:
   - `systemctl --user is-active hd-d3-test.service graphical-session.target`
     prints `inactive` twice;
   - `findmnt -rn -M "$MP"; echo rc=$?` prints `rc=1`;
   - `systemctl --user start hd-d3-test.service; echo rc=$?` fails and names
     `graphical-session.target` (`Requisite=`).

   Then `exit` and return to the graphical login (Ctrl+Alt+F1 or F2).
3. Log in to GNOME, run `. ~/hd-d3-test/env.sh` and `j "$(cat "$T/A.t0")"`.
   Expect:
   - the stop takes < 5 s;
   - `"unmounted"` with `"lazy":false` and `"flush_timed_out":false`;
   - no `Killing` line;
   - a new `Started` line after the login;
   - `ls "$MP"` works.

**B. Logout with dirty uploads.**

1. Run:

   ```bash
   cp "$T/src/big-logout.bin" "$MP/"
   cp "$T/src/small.txt" "$MP/small-logout.txt"
   sleep 8
   ctl mount --format json    # record uploads.queued and uploads.in_progress
   date -Is > "$T/B.t0"
   ```

   Then log out at once.
2. Log in, run `. ~/hd-d3-test/env.sh` and `j "$(cat "$T/B.t0")"`. Expect:
   - the stop takes 30–40 s;
   - `"uploads still pending at flush timeout"`. If the upload finished in
     under 30 s, record that and repeat with a 1 GiB file;
   - `"lazy":false`;
   - no `Killing` line.
3. Right after the login, `grep -rlE '"Dirty": true' "$T/cache/vfsMeta"` lists
   `big-logout.bin`, unless it has already re-uploaded.
4. Run the line below, then record the delay since the login:

   ```bash
   until rc size --json "$R/big-logout.bin" 2>/dev/null | grep -q '"bytes":314572800'; do sleep 5; done; date -Is
   ```

5. Check:
   - `rc md5sum "$R" --include big-logout.bin` matches the `big-logout` line
     of `"$T/src.md5"`;
   - `rc lsf "$R" | grep -c '^big-logout.bin$'` prints `1`, so the cancelled
     upload left no duplicate;
   - `small-logout.txt` is on Drive.

**C. Logout with open files.**

1. Run:

   ```bash
   systemd-run --user --unit=hd-d3-holder --collect -- sh -c 'exec 3<"$0"; exec sleep infinity' "$MP/small.txt"
   gnome-text-editor "$MP/u1.txt" &    # do not modify it
   date -Is > "$T/C.t0"
   ```

   Then log out. The holder survives the logout through linger.
2. Optional: from the text console (as in A2), run
   `cat /proc/$(systemctl --user show -p MainPID --value hd-d3-holder)/fd/3`
   and record the error. Expected: `Transport endpoint is not connected` or
   `No such device`.
3. Log in, then `j "$(cat "$T/C.t0")"`. Expect:
   - `"mount is busy, falling back to lazy unmount"`;
   - `"lazy":true`;
   - `"files held open, nothing to upload; not waiting"` (the editor is not modified), and no "uploads still pending" line (#309). A file modified and still open for write would instead cost the full flush wait and log `"dirty_metadata":1`;
   - the stop takes **up to about 6 s** (no flush wait; the 5 s FUSE-loop wait may still run);
   - no `Killing` line. If there is one, record it: the margin is too thin.

   The new mount is up after the login.
4. `systemctl --user stop hd-d3-holder`.

**D. Crash recovery (D3.1).**

1. `date -Is > "$T/D.t0"; systemctl --user kill --signal=SIGKILL hd-d3-test.service`.
2. `stat "$MP"` fails with `Transport endpoint is not connected`.
3. Wait 15 s, then `j "$(cat "$T/D.t0")"`. Expect:
   - the unit failed, then restarted after about 10 s;
   - `"recovered a stale FUSE mount left by a dead process"`;
   - `"mounted"`.

   `ls "$MP"` works. Record the time from the kill to `mounted`.

**E. Suspend/resume with network, idle.**

1. `date -Is > "$T/E.t0"; systemctl suspend`. Wake the machine after at
   least 60 s.
2. Run `journalctl -b --since "$(cat "$T/E.t0")" -u systemd-suspend.service --no-pager`,
   `k "$(cat "$T/E.t0")"` and `j "$(cat "$T/E.t0")"`. Record whether systemd
   froze `user.slice` and any freeze failure.
3. Check that `ls "$MP"`, `cat "$MP/small.txt"` and `ctl mount` all work.
4. `rc copyto "$T/src/small.txt" "$R/after-resume.txt"`, then time until
   `ls "$MP"` shows it. Expect up to about 30 s (the poll interval).

**F. Suspend with an upload in progress.**

1. `cp "$T/src/r1.bin" "$MP/up-suspend.bin"; sleep 8; date -Is > "$T/F.t0"; systemctl suspend`.
   Wake after 60 s.
2. Read the journals as in E2.
3. Time until `rc size --json "$R/up-suspend.bin" | grep -q '"bytes":209715200'`
   succeeds.
4. Check that `rc md5sum "$R" --include up-suspend.bin` equals the `r1.bin`
   line of `src.md5`, and that `rc lsf "$R" | grep -c '^up-suspend.bin$'`
   prints `1`.

**G. Freezer probe.**

*G1–G3: a natural read in flight.* One run each for N = 1, 2 and 3, each on a
file never read before:

1. Start the read and check that it is still running:

   ```bash
   cat "$MP/r$N.bin" > /dev/null & sleep 2
   kill -0 $! && { cat /proc/$!/wchan; echo; ps -o stat=,wchan:32= -p $!; }
   ```

   Expect a FUSE wait such as `request_wait_answer`. If `kill -0` fails, the
   read has already finished: this run does not count, so repeat it on the
   next unread file.
2. `date -Is > "$T/G$N.t0"; systemctl suspend`. Wake after 60 s.
3. Run `wait $!; echo cat-rc=$?` and read the journals as in E2.

*G4: deterministic, the daemon frozen before its client.*

1. Freeze the agent and start a read that must block:

   ```bash
   systemctl --user freeze hd-d3-test.service
   cat "$MP/r4.txt" > /dev/null & sleep 2      # blocks: the agent is frozen
   kill -0 $! && { cat /proc/$!/wchan; echo; }
   date -Is > "$T/G4.t0"; systemctl suspend
   ```

2. After waking: `systemctl --user thaw hd-d3-test.service; wait $!; echo cat-rc=$?`.
   Read the journals as in E2, then check that `ls "$MP"` works.
3. If the suspend aborted, thaw anyway and run `systemctl --user status hd-d3-test.service`.

*Record for each G run:*

- whether it slept (the `PM: suspend entry`/`exit` gap);
- any `Freezing ... failed`, `refusing to freeze`, `Failed to freeze` or
  `user.slice` line;
- the `cat` exit code;
- whether the mount was alive afterwards.

How to classify the results is in design section 6.7.

**H. Resume without network.** The probes have never been read or listed until
now.

1. `date -Is > "$T/H.t0"; nmcli networking off` (or the proxy alternative of
   "Decide before starting", item 3).
2. `systemctl suspend`; wake after 60 s.
3. Measure. Expect:
   - `time cat "$MP/small.txt"` returns at once (cached);
   - `time cat "$MP/offline-probe.txt"` returns `EIO` within D2's bound
     (seconds, not minutes);
   - `time ls "$MP/probe-dir"` gives the same `EIO` within the same bound;
   - `echo offline > "$MP/offline.txt"` succeeds at once (queued).
4. Run `nmcli networking on; date -Is`, then time until
   `rc lsf "$R" | grep -q '^offline.txt$'` succeeds (the trial saw up to 5 min
   of backoff). Then `time cat "$MP/offline-probe.txt"` succeeds.

**J. Trash guard (D2, #262).** Needs D2 (#252) merged into the build under
test (S7). Without it, "Move to Trash" succeeds and creates `.Trash-<uid>` on
Drive. The guard hides `.Trash` and `.Trash-<digits>` at the mount root and
refuses to create them (`EPERM`), so GLib cannot create its trash folder. This
test opens Files, so run it after H. The mount root is the root of `$R`, so
Drive and the mount are checked at the same level.

1. Baseline and fixtures. The first `rc lsf` must not list a trash folder. If
   one exists from an earlier run, record it: the guard only hides existing
   folders, so it stays on Drive.

   ```bash
   date -Is > "$T/J.t0"
   rc lsf "$R" | grep -E '^\.Trash' ; echo "baseline grep rc=$?"   # rc=1 expected
   echo j1 > "$MP/trash-j1.txt"; echo j2 > "$MP/trash-j2.txt"; echo j3 > "$MP/trash-j3.txt"
   sleep 8; rc lsf "$R" | grep -c '^trash-j'                       # expect 3
   ```

2. Files. Open `$MP` in GNOME Files, right-click `trash-j1.txt` and choose
   "Move to Trash". Expect:
   - Files says the file cannot be moved to the trash, or offers "Delete
     permanently". Record the exact wording. Choose Cancel for now;
   - `ls -a "$MP" | grep -c '^\.Trash'` prints `0`;
   - `rc lsf "$R" | grep -E '^\.Trash'` prints nothing, and `trash-j1.txt` is
     still listed by `rc lsf "$R"`.
3. Terminal. Run `gio trash "$MP/trash-j2.txt"; echo rc=$?`. Expect an error
   and a non-zero rc (record the message), the file still present, and the same
   two empty `.Trash` checks as in step 2.
4. Delete permanently. In Files, right-click `trash-j1.txt` again and choose
   "Delete permanently" (or press Shift+Delete) and confirm. Then run:

   ```bash
   sleep 8
   ls "$MP" | grep -c '^trash-j1.txt$'                       # expect 0
   rc lsf "$R" | grep -c '^trash-j1.txt$'                    # expect 0
   rc lsf "$R" --drive-trashed-only | grep '^trash-j1.txt$'  # see below
   rc lsf "$R" | grep -E '^\.Trash'                          # expect nothing
   ```

   Expected: the file is in the Drive trash, not hard-deleted, because the
   Drive backend's `use_trash` defaults to true (rclone `backend/drive`; the
   design notes in `desktop-guardfs.md` section 5.8 and `desktop-mode.md` list
   it as inferred, and no override was found in homedrive's desktop code). If
   the `--drive-trashed-only` line prints nothing, the file was hard-deleted:
   record that as a finding and do not assume either outcome. Also record
   whether `trash-j1.txt` shows under "Trash" in the Drive web UI, if you look.
5. Leave `trash-j2.txt` and `trash-j3.txt`; the final `rc purge` removes them.
   Record whether any `.Trash` name ever showed up on Drive or at `$MP`: that
   is a failure of #262.

**Optional.**

- **I1.** Log in with networking off, then turn it on. Record the time until
  the mount appears; the restart backoff bounds it at 120 s.
- **I2.** Reboot while logged in, with a dirty file. Read
  `journalctl --user -b -1 -u hd-d3-test.service` to see whether the flush had
  network.
- **I3.** Install the autostart file of design section 6.4 as
  `~/.config/autostart/hd-d3-test.desktop`, with `Exec=` written out as the
  test binary and `--config`. Run `systemctl --user daemon-reload`, then
  `systemctl --user list-units --all --no-pager | grep -i 'hd.*autostart'`.
  Expect nothing. **Delete the file before the next login.**
- **I4.** Open `$MP` in Files and copy `r2.bin` to `/tmp` while running
  `systemctl suspend`. Read the journals as in E2.

## Record (attach to #178)

| Test | Stop duration | `lazy` / `flush_timed_out` | `Killing`? | Upload / re-upload delay | md5 ok, duplicates | Slept? Freeze lines | `cat` rc | Mount after | Notes |
|---|---|---|---|---|---|---|---|---|---|
| A, B, C, D, E, F, G1–G4, H | | | | | | | | | |
| J (trash guard, #262): Files message, `gio trash` rc and message, `.Trash*` on Drive / at `$MP` (expect none), `--drive-trashed-only` lists the file? | | | | | | | | | |

Also attach `~/hd-d3-before.txt` and the decision (S0 or D3.4), with the line
that decided it.

## Clean up, and verify that nothing is left

```bash
. ~/hd-d3-test/env.sh
systemctl --user thaw hd-d3-test.service 2>/dev/null
systemctl --user disable --now hd-d3-test.service
systemctl --user stop hd-d3-holder.service 2>/dev/null
rm -f ~/.config/systemd/user/hd-d3-test.service ~/.config/autostart/hd-d3-test.desktop
systemctl --user daemon-reload; systemctl --user reset-failed hd-d3-test.service hd-d3-holder.service 2>/dev/null
findmnt -rn -M "$MP" && fusermount3 -u -z "$MP"
nmcli networking on
rc purge --drive-use-trash=false "$R"
# remove the scratch dirs (and both token copies) only if nothing is mounted under them
! findmnt -rn -M "$MP" && rm -rf --one-file-system "$RT" "$T"
# verify
systemctl --user list-unit-files 'hd-d3*' --no-pager    # expect: 0 unit files listed
ls ~/.config/systemd/user/graphical-session.target.wants/ | grep hd-d3   # expect nothing
findmnt -rn -t fuse.rclone                              # same lines as in ~/hd-d3-before.txt
systemctl --user show homedrive.service -p ActiveEnterTimestamp -p NRestarts -p MainPID   # same as before
```
