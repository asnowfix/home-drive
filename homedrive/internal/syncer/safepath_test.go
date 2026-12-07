package syncer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalPathFor_Cases(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	tests := []struct {
		name    string
		rel     string
		wantErr bool
	}{
		{"plain", "a/b.txt", false},
		{"parent", "../x", true},
		{"inner_escape", "a/../../x", true},
		{"inner_dotdot", "a/../b", true},
		{"absolute", "/abs", true},
		{"empty", "", true},
		{"dot", ".", true},
		{"dotdot", "..", true},
		{"nul", "a\x00b", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := localPathFor(root, tt.rel)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrUnsafeRemotePath) {
				t.Errorf("err = %v, want ErrUnsafeRemotePath", err)
			}
			if err == nil && got != filepath.Join(root, filepath.FromSlash(tt.rel)) {
				t.Errorf("path = %q", got)
			}
		})
	}
}

// issue #191: a Drive-fed local path must never be, or go through, a symlink.
func TestLocalPathFor_ThroughSymlink_Cases(t *testing.T) {
	skipIfNoSymlinks(t)
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"dirlink":  "real",
		"filelink": "real/f.txt",
		"dangling": "nowhere",
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name    string
		rel     string
		wantErr bool
	}{
		{"under_real_dir", "real/new.txt", false},
		{"missing_dirs", "a/b/c.txt", false},
		{"under_dir_link", "dirlink/new.txt", true},
		{"deep_under_dir_link", "dirlink/x/y/z.txt", true},
		{"is_file_link", "filelink", true},
		{"is_dangling_link", "dangling", true},
		{"under_dangling_link", "dangling/x", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := localPathFor(root, tt.rel)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && (!errors.Is(err, ErrThroughSymlink) || !errors.Is(err, ErrUnsafeRemotePath)) {
				t.Errorf("err = %v, want ErrThroughSymlink wrapping ErrUnsafeRemotePath", err)
			}
		})
	}
}

// issue #166: a symlinked directory inside local_root must never let a
// Drive-derived write or delete escape it, and no symlink is ever pushed.
// Every test below uses temp dirs and the mock RemoteFS only.

// escapeFixture builds base/root (holding link -> ../outside, plus a real
// file) and base/outside (holding victim.txt). It returns both directories.
func escapeFixture(t *testing.T) (root, outside string) {
	t.Helper()
	skipIfNoSymlinks(t)
	base := t.TempDir()
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	for _, d := range []string{root, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	createLocalFile(t, base, "outside/victim.txt", deleteT0)
	createLocalFile(t, base, "root/real.txt", deleteT0)
	if err := os.Symlink("../outside", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	return root, outside
}

// assertOutsideUntouched fails when anything was written into, or removed
// from, the directory a link points at.
func assertOutsideUntouched(t *testing.T, outside string) {
	t.Helper()
	ents, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 || ents[0].Name() != "victim.txt" {
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Errorf("outside dir = %v, want only victim.txt (a Drive write or delete went through the link)", names)
	}
}

// The #166 reproduction: link -> ../outside and a remote file link/evil.txt.
// One bisync execute() used to write outside/evil.txt and push "link".
func TestBisync_SymlinkedDir_NoWriteThroughLink(t *testing.T) {
	root, outside := escapeFixture(t)
	b, _, remote, journal, _, _ := newTestBisync(t, root, false)
	var logBuf bytes.Buffer
	b.links = NewSymlinkTracker(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	remote.Seed("link/evil.txt", deleteT0, "m1")
	remote.Seed("link/deep/er/evil2.txt", deleteT0, "m2")

	b.execute(context.Background())

	assertOutsideUntouched(t, outside)
	if len(remote.getCopyCalls()) != 1 || remote.getCopyCalls()[0] != filepath.Join(root, "real.txt") {
		t.Errorf("CopyFile calls = %v, want only root/real.txt (the symlink was pushed)", remote.getCopyCalls())
	}
	if journal.Exists("link/evil.txt") {
		t.Error("a refused write was journaled")
	}
	if len(remote.downloadedFiles) != 0 {
		t.Errorf("downloads = %v, want none", remote.downloadedFiles)
	}
	if got := strings.Count(logBuf.String(), `"msg":"symlink skipped: not synced"`); got != 1 {
		t.Errorf("symlink ERROR lines = %d, want 1; log: %s", got, logBuf.String())
	}
}

// pullOnce runs one Puller poll over changes and returns the log output.
func pullOnce(t *testing.T, root string, st *mockStore, changes []Change) (*mockRemoteFS, string) {
	t.Helper()
	var logBuf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logBuf, nil))
	remote := newMockRemoteFS()
	remote.startToken = "start-1"
	remote.changes["start-1"] = Changes{Items: changes, NextPageToken: "token-2"}
	p := NewPuller(
		PullerConfig{Remover: osRemover{}, Interval: 30 * time.Second, LocalRoot: root, ConflictPolicy: PolicyNewerWins},
		remote, st, newMockAuditLogger(), newMockPublisher(), log, fixedClock(subtreeT0),
	)
	_ = p.PollOnce(context.Background())
	return remote, logBuf.String()
}

// A remote delete (Changes API) of a path under a symlinked directory must
// not remove the file the link points at, and is refused at ERROR.
func TestPuller_SymlinkedDir_DeleteNotAppliedThroughLink(t *testing.T) {
	root, outside := escapeFixture(t)
	st := newMockStore()
	putBaseline(t, st, "link/victim.txt", "")

	_, logs := pullOnce(t, root, st, []Change{{Path: "link/victim.txt", Deleted: true}})

	if _, err := os.Lstat(filepath.Join(outside, "victim.txt")); err != nil {
		t.Errorf("outside/victim.txt removed through the link: %v", err)
	}
	if !strings.Contains(logs, `"level":"ERROR"`) || !strings.Contains(logs, "link/victim.txt") {
		t.Errorf("no ERROR naming the refused path; log: %s", logs)
	}
}

// A remote file under a symlinked directory, seen by the puller, is not
// written through the link and is refused at ERROR.
func TestPuller_SymlinkedDir_WriteNotAppliedThroughLink(t *testing.T) {
	root, outside := escapeFixture(t)
	obj := RemoteObject{Path: "link/evil.txt", Size: 5, MD5: "m1", ModTime: deleteT0, RemoteID: "id-1"}

	remote, logs := pullOnce(t, root, newMockStore(),
		[]Change{{Path: "link/evil.txt", Object: &obj}})

	assertOutsideUntouched(t, outside)
	if len(remote.downloadedFiles) != 0 {
		t.Errorf("downloads = %v, want none", remote.downloadedFiles)
	}
	if !strings.Contains(logs, `"level":"ERROR"`) || !strings.Contains(logs, "link/evil.txt") {
		t.Errorf("no ERROR naming the refused path; log: %s", logs)
	}
}

// Bisync: a journaled path under the link, gone from Drive, is not deleted
// locally through the link.
func TestBisync_SymlinkedDir_DeleteNotAppliedThroughLink(t *testing.T) {
	root, outside := escapeFixture(t)
	b, _, remote, journal, _, _ := newTestBisync(t, root, false)
	seedBystander(t, root, remote, journal)
	seedBaseline(journal, "link/victim.txt") // journaled, absent from Drive

	b.execute(context.Background())

	if _, err := os.Lstat(filepath.Join(outside, "victim.txt")); err != nil {
		t.Errorf("outside/victim.txt removed through the link: %v", err)
	}
}

// A folder deleted on Drive sweeps its journaled descendants; one of them
// sitting under a symlinked subdirectory must not be removed through it.
func TestPuller_SymlinkedDir_FolderSweepNotThroughLink(t *testing.T) {
	root, outside := escapeFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../outside", filepath.Join(root, "dir", "sub")); err != nil {
		t.Fatal(err)
	}
	st := newMockStore()
	putBaseline(t, st, "dir/sub/victim.txt", "")
	// Unmodified since its journal fingerprint: a plain sweep would remove it.
	if err := os.Chtimes(filepath.Join(outside, "victim.txt"), subtreeT0, subtreeT0); err != nil {
		t.Fatal(err)
	}

	_, logs := pullOnce(t, root, st, []Change{{Path: "dir", Deleted: true}})

	if _, err := os.Lstat(filepath.Join(outside, "victim.txt")); err != nil {
		t.Errorf("outside/victim.txt removed through the link: %v", err)
	}
	if !strings.Contains(logs, `"level":"ERROR"`) || !strings.Contains(logs, "dir/sub/victim.txt") {
		t.Errorf("no ERROR naming the refused path; log: %s", logs)
	}
}

func TestSymlinkedAncestor_Cases(t *testing.T) {
	root, _ := escapeFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "plain", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		rel  string
		want bool
	}{
		{"top_level_file", "real.txt", false},
		{"under_real_dir", "plain/sub/f.txt", false},
		{"link_itself_is_not_an_ancestor", "link", false},
		{"under_link", "link/f.txt", true},
		{"deep_under_link", "link/a/b/f.txt", true},
		{"missing_dirs", "nope/a/f.txt", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := symlinkedAncestor(root, tt.rel); got != tt.want {
				t.Errorf("symlinkedAncestor(%q) = %v, want %v", tt.rel, got, tt.want)
			}
		})
	}
}
