package desktop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
)

func TestIssueTable_RecordClear(t *testing.T) {
	now := t0
	var edits []string
	tab := newIssueTable(func() time.Time { return now }, func(p string) { edits = append(edits, p) })

	tab.Record("a", codeUploadFailed, "upload", errors.New("boom"))
	now = now.Add(time.Minute)
	tab.Record("a", codeUploadFailed, "upload", errors.New("boom again"))
	got, ok := tab.Lookup("a")
	if !ok || got.Tries != 2 || !got.Since.Equal(t0) || got.Message != "boom again" || got.Code != codeUploadFailed {
		t.Fatalf("after two failures: %+v %v", got, ok)
	}
	// Another code starts a new streak.
	tab.Record("a", codeDownloadFailed, "download", errors.New("x"))
	if got, _ = tab.Lookup("a"); got.Tries != 1 || !got.Since.Equal(now) || got.Code != codeDownloadFailed {
		t.Errorf("new streak: %+v", got)
	}
	tab.Clear("a")
	tab.Clear("a") // nothing left: no second edit
	if _, ok := tab.Lookup("a"); ok {
		t.Error("entry survived Clear")
	}
	if want := "a a a a"; strings.Join(edits, " ") != want { // 3 records, 1 effective Clear
		t.Errorf("edits = %v, want %q", edits, want)
	}
}

func TestIssueTable_ClearPrefix(t *testing.T) {
	tests := []struct {
		name   string
		dir    string
		kept   []string
		edited []string
	}{
		{"folder and everything below", "d", []string{"dd/z", "other"}, []string{"d", "d/sub/y", "d/x"}},
		{"nested folder only", "d/sub", []string{"d", "d/x", "dd/z", "other"}, []string{"d/sub/y"}},
		{"a name sharing the prefix is kept", "dd", []string{"d", "d/x", "d/sub/y", "other"}, []string{"dd/z"}},
		{"no such folder", "nope", []string{"d", "d/x", "d/sub/y", "dd/z", "other"}, nil},
		{"a file path is itself cleared", "other", []string{"d", "d/x", "d/sub/y", "dd/z"}, []string{"other"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var edits []string
			tab := newIssueTable(nil, func(p string) { edits = append(edits, p) })
			all := []string{"d", "d/x", "d/sub/y", "dd/z", "other"}
			for _, p := range all {
				tab.Record(p, codeUploadFailed, "upload", errors.New("e"))
			}
			edits = nil
			tab.ClearPrefix(tc.dir)
			for _, p := range all {
				_, ok := tab.Lookup(p)
				if want := slices.Contains(tc.kept, p); ok != want {
					t.Errorf("Lookup(%q) = %v, want %v", p, ok, want)
				}
			}
			slices.Sort(edits)
			if !slices.Equal(edits, tc.edited) {
				t.Errorf("edited = %v, want %v", edits, tc.edited)
			}
			if tab.order.Len() != len(tc.kept) || len(tab.byKey) != len(tc.kept) {
				t.Errorf("list %d, map %d entries, want %d", tab.order.Len(), len(tab.byKey), len(tc.kept))
			}
		})
	}
}

func TestIssueTable_LRU(t *testing.T) {
	tab := newIssueTable(nil, nil)
	for i := 0; i < maxIssues+5; i++ {
		tab.Record(fmt.Sprintf("p%d", i), codeUploadFailed, "upload", errors.New("e"))
		if i == maxIssues {
			tab.Record("p0", codeUploadFailed, "upload", errors.New("e")) // p0 becomes recent
		}
	}
	if n := tab.order.Len(); n != maxIssues || len(tab.byKey) != maxIssues {
		t.Fatalf("len = %d / %d, want %d", n, len(tab.byKey), maxIssues)
	}
	if _, ok := tab.Lookup("p1"); ok {
		t.Error("the oldest entry survived")
	}
	if _, ok := tab.Lookup("p0"); !ok {
		t.Error("a refreshed entry was dropped")
	}
	if _, ok := tab.Lookup(fmt.Sprintf("p%d", maxIssues+4)); !ok {
		t.Error("the newest entry is missing")
	}
}

func TestIssueTable_Message(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want func(string) bool
	}{
		{"nil", nil, func(s string) bool { return s == "" }},
		{"plain", errors.New("googleapi: Error 403: rate limit"), func(s string) bool { return s == "googleapi: Error 403: rate limit" }},
		{"query stripped", errors.New(`Get "https://www.googleapis.com/drive/v3/files/ID?alt=media&key=SECRET": EOF`),
			func(s string) bool { return s == `Get "https://www.googleapis.com/drive/v3/files/ID": EOF` }},
		{"two urls", errors.New("a http://x/y?q=1 then https://z?r=2 end"),
			func(s string) bool { return s == "a http://x/y then https://z end" }},
		{"question mark outside a URL kept", errors.New("what? really"), func(s string) bool { return s == "what? really" }},
		{"cut at 256", errors.New(strings.Repeat("a", 1000)), func(s string) bool { return len(s) == maxIssueMessage }},
		{"cut on a rune boundary", errors.New(strings.Repeat("é", 200)), func(s string) bool {
			return len(s) == maxIssueMessage && utf8.ValidString(s) // 128 two-byte runes
		}},
		{"cut inside a rune", errors.New("a" + strings.Repeat("é", 200)), func(s string) bool {
			return len(s) == maxIssueMessage-1 && utf8.ValidString(s)
		}},
		{"invalid UTF-8", errors.New("bad \xff byte"), func(s string) bool { return utf8.ValidString(s) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := issueMessage(tc.err); !tc.want(got) {
				t.Errorf("issueMessage = %q (%d bytes)", got, len(got))
			}
		})
	}
}

func TestIssueTable_Wiring(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("drive said no")
	tests := []struct {
		name string
		do   func(g *GuardFs, f *fakeDriveFs)
		path string
		want string // code, "" for no entry
	}{
		{"Put failure records upload_failed", func(g *GuardFs, f *fakeDriveFs) {
			f.fail("Put", boom)
			_, _ = g.Put(ctx, strings.NewReader("x"), srcInfo("a", t0))
		}, "a", codeUploadFailed},
		{"Put success clears", func(g *GuardFs, f *fakeDriveFs) {
			f.fail("Put", boom)
			_, _ = g.Put(ctx, strings.NewReader("x"), srcInfo("a", t0))
			_, _ = g.Put(ctx, strings.NewReader("x"), srcInfo("a", t0))
		}, "a", ""},
		{"Update failure records upload_failed", func(g *GuardFs, f *fakeDriveFs) {
			f.seed("a", "one", t0)
			o, _ := g.NewObject(ctx, "a")
			f.fail("NewObject", boom)
			_ = o.Update(ctx, strings.NewReader("x"), srcInfo("a", t0))
		}, "a", codeUploadFailed},
		{"Open failure records download_failed", func(g *GuardFs, f *fakeDriveFs) {
			f.seed("a", "one", t0)
			o, _ := g.NewObject(ctx, "a")
			f.fail("Open", boom)
			_, _ = o.Open(ctx)
		}, "a", codeDownloadFailed},
		{"Open success clears", func(g *GuardFs, f *fakeDriveFs) {
			f.seed("a", "one", t0)
			o, _ := g.NewObject(ctx, "a")
			f.fail("Open", boom)
			_, _ = o.Open(ctx)
			rc, err := o.Open(ctx)
			if err == nil {
				_ = rc.Close()
			}
		}, "a", ""},
		{"Open refused as unreachable is not recorded", func(g *GuardFs, f *fakeDriveFs) {
			f.seed("a", "one", t0)
			o, _ := g.NewObject(ctx, "a")
			f.fail("Open", fmt.Errorf("%w: open", ErrDriveUnreachable))
			_, _ = o.Open(ctx)
		}, "a", ""},
		{"Open timeout is recorded", func(g *GuardFs, f *fakeDriveFs) {
			f.seed("a", "one", t0)
			o, _ := g.NewObject(ctx, "a")
			f.fail("Open", fmt.Errorf("%w: open", ErrRemoteTimeout))
			_, _ = o.Open(ctx)
		}, "a", codeDownloadFailed},
		{"cancellation is not recorded", func(g *GuardFs, f *fakeDriveFs) {
			f.seed("a", "one", t0)
			o, _ := g.NewObject(ctx, "a")
			f.fail("Open", context.Canceled)
			_, _ = o.Open(ctx)
		}, "a", ""},
		{"a not-ready guard is not recorded", func(g *GuardFs, _ *fakeDriveFs) {
			g.cache.Store(nil)
			_, _ = g.Put(ctx, strings.NewReader("x"), srcInfo("a", t0))
		}, "a", ""},
		{"Remove clears", func(g *GuardFs, f *fakeDriveFs) {
			f.seed("a", "one", t0)
			o, _ := g.NewObject(ctx, "a")
			g.issues.Record("a", codeDownloadFailed, "download", boom)
			_ = o.Remove(ctx)
		}, "a", ""},
		{"Move clears the source", func(g *GuardFs, f *fakeDriveFs) {
			f.seed("a", "one", t0)
			o, _ := g.NewObject(ctx, "a")
			g.issues.Record("a", codeUploadFailed, "upload", boom)
			_, _ = g.Move(ctx, o, "b")
		}, "a", ""},
		{"a failed Remove keeps the entry", func(g *GuardFs, f *fakeDriveFs) {
			f.seed("a", "one", t0)
			o, _ := g.NewObject(ctx, "a")
			g.issues.Record("a", codeUploadFailed, "upload", boom)
			f.fail("Remove", boom)
			_ = o.Remove(ctx)
		}, "a", codeUploadFailed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g, f := newGuard(t)
			tc.do(g, f)
			got, ok := g.issues.Lookup(tc.path)
			if tc.want == "" && ok {
				t.Fatalf("unexpected issue %+v", got)
			}
			if tc.want != "" && (!ok || got.Code != tc.want) {
				t.Fatalf("issue = %+v %v, want code %s", got, ok, tc.want)
			}
		})
	}
}

// TestIssueTable_FeedRecord checks that a change of the table reaches the
// change feed as an item record, and that a Clear of an unknown path does not.
func TestIssueTable_FeedRecord(t *testing.T) {
	ctx := context.Background()
	g, f := newGuard(t)
	clk := &orderClock{}
	fd := feed.New(feed.Options{Clock: clk})
	g.SetFeed(fd)
	f.fail("Put", errors.New("no"))
	_, _ = g.Put(ctx, strings.NewReader("x"), srcInfo("a", t0))
	_, _ = g.Put(ctx, strings.NewReader("x"), srcInfo("a", t0)) // succeeds: Clear
	_, _ = g.Put(ctx, strings.NewReader("x"), srcInfo("b", t0)) // succeeds, nothing to clear
	clk.flush()
	recs, _, _ := fd.Poll(ctx, 0, 0)
	// The ring merges the record of the failure and of the clear.
	if len(recs) != 1 || recs[0].Path != "a" || recs[0].Kind != feed.KindItem {
		t.Errorf("records = %+v, want one item record for a and none for b", recs)
	}
}
