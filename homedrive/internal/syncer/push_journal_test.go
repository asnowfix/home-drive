package syncer

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var pushTestMtime = time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

// adoptIdenticalRemote must not read through a symlinked ancestor (issue
// #166): a baseline-less journal entry under a link, whose target file is
// byte-identical to the remote object, is neither hashed nor journaled, and
// the refusal is logged once at ERROR.
func TestPuller_AdoptIdenticalRemote_ThroughSymlink_Refused(t *testing.T) {
	root, outside := escapeFixture(t)
	if err := os.WriteFile(filepath.Join(outside, "victim.txt"), []byte("same"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := md5.Sum([]byte("same"))
	obj := RemoteObject{
		Path: "link/victim.txt", Size: 4, MD5: hex.EncodeToString(sum[:]),
		ModTime: deleteT0, RemoteID: "id-1",
	}
	st := newMockStore()
	if err := st.Put(context.Background(), JournalEntry{Path: "link/victim.txt"}); err != nil {
		t.Fatal(err)
	}

	_, logs := pullOnce(t, root, st, []Change{{Path: "link/victim.txt", Object: &obj}})

	e, _, _ := st.Get(context.Background(), "link/victim.txt")
	if e.RemoteMD5 != "" || !e.LocalMtime.IsZero() {
		t.Errorf("journal adopted a state read through the link: %+v", e)
	}
	if got := strings.Count(logs, `"level":"ERROR"`); got != 1 || !strings.Contains(logs, "link/victim.txt") {
		t.Errorf("want one ERROR naming the path, got %d; log: %s", got, logs)
	}
}

// Regular path: a baseline-less entry with identical content is adopted.
func TestPuller_AdoptIdenticalRemote_RegularFile_Adopted(t *testing.T) {
	root := t.TempDir()
	writeTestFileWithMtime(t, filepath.Join(root, "f.txt"), "same", deleteT0)
	sum := md5.Sum([]byte("same"))
	obj := RemoteObject{
		Path: "f.txt", Size: 4, MD5: hex.EncodeToString(sum[:]),
		ModTime: deleteT0, RemoteID: "id-1",
	}
	st := newMockStore()
	if err := st.Put(context.Background(), JournalEntry{Path: "f.txt"}); err != nil {
		t.Fatal(err)
	}

	pullOnce(t, root, st, []Change{{Path: "f.txt", Object: &obj}})

	e, _, _ := st.Get(context.Background(), "f.txt")
	if e.RemoteMD5 != obj.MD5 {
		t.Errorf("RemoteMD5 = %q, want adopted %q", e.RemoteMD5, obj.MD5)
	}
}

// pushFile pushes rel (content, mtime) through a real Syncer against the
// mock remote and returns the fixtures.
func pushFile(t *testing.T, rel, content string) (root string, remote *mockRemoteFS, store *mockStore) {
	t.Helper()
	root = t.TempDir()
	writeTestFileWithMtime(t, filepath.Join(root, filepath.FromSlash(rel)), content, pushTestMtime)
	remote = newMockRemoteFS()
	store = newMockStore()
	cfg := DefaultConfig()
	cfg.LocalRoot = root
	s := New(cfg, remote, store, newMockAuditLogger(), newMockPublisher(),
		newDiscardLogger(), WithSleepFunc(noSleep))
	s.handleEvent(context.Background(), Event{Path: rel, Op: OpCreate, At: pushTestMtime})
	if _, ok := remote.files[rel]; !ok {
		t.Fatalf("push did not create remote object %s", rel)
	}
	return root, remote, store
}

// pullBack feeds obj to a Puller sharing root/remote/store, as the Changes
// API reports it after an upload.
func pullBack(t *testing.T, root string, remote *mockRemoteFS, store *mockStore, obj RemoteObject) {
	t.Helper()
	remote.startToken = "t1"
	remote.changes["t1"] = Changes{
		Items:         []Change{{Path: obj.Path, Object: &obj}},
		NextPageToken: "t2",
	}
	p := NewPuller(
		PullerConfig{Remover: osRemover{}, Interval: 30 * time.Second, LocalRoot: root, ConflictPolicy: PolicyNewerWins},
		remote, store, newMockAuditLogger(), newMockPublisher(),
		newDiscardLogger(), fixedClock(pushTestMtime.Add(time.Minute)),
	)
	if err := p.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
}

func assertNoConflict(t *testing.T, remote *mockRemoteFS, store *mockStore) {
	t.Helper()
	if mv := remote.getMoveCalls(); len(mv) != 0 {
		t.Errorf("expected no remote rename (.old.N), got %v", mv)
	}
	if n := len(remote.downloadedFiles); n != 0 {
		t.Errorf("expected no download, got %d", n)
	}
	for p := range store.entries {
		if strings.Contains(p, ".old.") {
			t.Errorf("unexpected conflict journal entry %s", p)
		}
	}
}

func TestPush_PullOfOwnUploadIsNotConflict(t *testing.T) {
	for _, rel := range []string{"push-test.txt", "hd-test/push-test.txt"} {
		t.Run(rel, func(t *testing.T) {
			root, remote, store := pushFile(t, rel, "identical content\n")
			pullBack(t, root, remote, store, remote.files[rel])
			assertNoConflict(t, remote, store)
		})
	}
}

func TestPush_JournalsRemoteObjectAndLocalMtime(t *testing.T) {
	_, remote, store := pushFile(t, "a/b.txt", "hello")
	obj := remote.files["a/b.txt"]
	e, ok := store.entries["a/b.txt"]
	if !ok {
		t.Fatal("no journal entry for pushed file")
	}
	if !e.LocalMtime.Equal(pushTestMtime) {
		t.Errorf("LocalMtime = %v, want %v", e.LocalMtime, pushTestMtime)
	}
	if e.RemoteMD5 != obj.MD5 || e.RemoteMD5 == "" {
		t.Errorf("RemoteMD5 = %q, want %q", e.RemoteMD5, obj.MD5)
	}
	if !e.RemoteMtime.Equal(obj.ModTime) || e.RemoteID != obj.RemoteID {
		t.Errorf("remote state not journaled: %+v vs %+v", e, obj)
	}
	if e.LastOrigin != "local" {
		t.Errorf("LastOrigin = %q, want local", e.LastOrigin)
	}
}

// A pre-fix journal entry (path + LastSyncedAt only) must not turn a
// byte-identical remote copy into a conflict, but a remote copy with
// different content and the same mtime must still be one.
func TestPull_UnknownBaseline(t *testing.T) {
	tests := []struct {
		name         string
		local        string
		remote       string
		wantConflict bool
	}{
		{"identical_content", "same", "same", false},
		{"different_content_equal_mtime", "mine", "theirs", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, remote, store := pushFile(t, "f.txt", tt.local)
			// Simulate a journal written before the fix.
			store.entries["f.txt"] = JournalEntry{
				Path: "f.txt", LastSyncedAt: pushTestMtime, LastOrigin: "local",
			}
			// The remote object is what the other side holds.
			src := filepath.Join(t.TempDir(), "f.txt")
			writeTestFileWithMtime(t, src, tt.remote, pushTestMtime)
			obj, err := remote.CopyFile(context.Background(), src, "")
			if err != nil {
				t.Fatal(err)
			}
			pullBack(t, root, remote, store, obj)
			if tt.wantConflict {
				if len(remote.getMoveCalls()) == 0 {
					t.Error("genuine conflict not detected: no .old.N rename")
				}
				return
			}
			assertNoConflict(t, remote, store)
			if e := store.entries["f.txt"]; e.RemoteMD5 != obj.MD5 || e.LocalMtime.IsZero() {
				t.Errorf("baseline not adopted: %+v", e)
			}
		})
	}
}

// R8 (#152 review): a file edited while it was uploaded must not have the
// post-edit mtime journaled as the synced baseline, or a later Drive
// deletion would read the edit as "unchanged" and delete it.
func TestPushEntry_EditDuringUpload(t *testing.T) {
	tests := []struct {
		name      string
		fileMtime time.Time
		want      time.Time
	}{
		{name: "unchanged_since_upload", fileMtime: pushTestMtime, want: pushTestMtime},
		{name: "within_tolerance", fileMtime: pushTestMtime.Add(500 * time.Millisecond),
			want: pushTestMtime.Add(500 * time.Millisecond)},
		{name: "edited_during_upload", fileMtime: pushTestMtime.Add(time.Minute), want: pushTestMtime},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFileWithMtime(t, filepath.Join(root, "f.txt"), "x", tt.fileMtime)
			cfg := DefaultConfig()
			cfg.LocalRoot = root
			s := New(cfg, newMockRemoteFS(), newMockStore(), newMockAuditLogger(),
				newMockPublisher(), newDiscardLogger(), WithSleepFunc(noSleep))

			e := s.pushEntry("f.txt", &RemoteObject{Path: "f.txt", ModTime: pushTestMtime, MD5: "m"})

			if !e.LocalMtime.Equal(tt.want) {
				t.Errorf("LocalMtime = %v, want %v", e.LocalMtime, tt.want)
			}
		})
	}
}
