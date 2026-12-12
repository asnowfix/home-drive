package desktop

import (
	"fmt"
	"strings"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

func newNames(clk remoteClock) *listedDirs { return newListedDirs(clk, 5*time.Minute) }

// listed stores dir with names, as GuardFs.List does.
func listed(l *listedDirs, dir string, names ...string) {
	epoch, at := l.begin()
	var all []string
	for _, n := range names {
		all = append(all, blockedNames(n)...)
	}
	l.store(dir, epoch, at, all)
}

func isFree(l *listedDirs, dir, name string) bool {
	_, ok := l.freeIn(dir, blockedNames(name))
	return ok
}

func TestListedDirs_Free(t *testing.T) {
	tests := []struct {
		name string
		dir  string
		ask  string
		want bool
	}{
		{"absent name", "d", "new.txt", true},
		{"present name", "d", "a.txt", false},
		{"present name, other case", "d", "A.TXT", false},
		{"unlisted folder", "other", "new.txt", false},
		{"native Google file stem", "d", "Budget", false},
		{"shown name of a link file", "d", "Budget.gdoc.html", false},
		{"drive name of a link file", "d", "Budget.link.html", false},
		{"shown name whose stem is a plain file", "d", "plain.gsheet.html", false},
		{"free shown name", "d", "Other.gdoc.html", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l := newNames(newRemoteFakeClock())
			listed(l, "d", "a.txt", "Budget.link.html", "Budget.gdoc.html", "plain")
			if got := isFree(l, tc.dir, tc.ask); got != tc.want {
				t.Errorf("free(%s/%s) = %v, want %v", tc.dir, tc.ask, got, tc.want)
			}
		})
	}
}

func TestListedDirs_Age(t *testing.T) {
	tests := []struct {
		name string
		wait time.Duration
		want bool
	}{
		{"just listed", 0, true},
		{"at the bound", 5 * time.Minute, true},
		{"past the bound", 5*time.Minute + time.Nanosecond, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clk := newRemoteFakeClock()
			l := newNames(clk)
			listed(l, "d", "a")
			clk.Advance(tc.wait)
			if got := isFree(l, "d", "new"); got != tc.want {
				t.Errorf("free after %v = %v, want %v", tc.wait, got, tc.want)
			}
			if !tc.want && l.total != 0 {
				t.Errorf("an expired record still holds %d names", l.total)
			}
		})
	}
}

func TestListedDirs_Invalidation(t *testing.T) {
	tests := []struct {
		name    string
		act     func(l *listedDirs)
		wantD   bool // folder "d" still free
		wantSub bool // folder "d/sub" still free
	}{
		{"nothing", func(*listedDirs) {}, true, true},
		{"file changed in d", func(l *listedDirs) { l.changed("d/x", rclonefs.EntryObject) }, false, true},
		{"file changed in d/sub", func(l *listedDirs) { l.changed("d/sub/x", rclonefs.EntryObject) }, true, false},
		{"d itself changed (a folder)", func(l *listedDirs) { l.changed("d", rclonefs.EntryDirectory) }, false, false},
		{"d/sub changed (a folder)", func(l *listedDirs) { l.changed("d/sub", rclonefs.EntryDirectory) }, false, false},
		{"sibling with the same prefix", func(l *listedDirs) { l.changed("d2", rclonefs.EntryDirectory) }, true, true},
		{"root changed", func(l *listedDirs) { l.changed("", rclonefs.EntryDirectory) }, false, false},
		{"file at the root", func(l *listedDirs) { l.changed("top.txt", rclonefs.EntryObject) }, true, true},
		{"drop d", func(l *listedDirs) { l.drop("d") }, false, true},
		{"dropTree d", func(l *listedDirs) { l.dropTree("d") }, false, false},
		{"dropTree d2 keeps d", func(l *listedDirs) { l.dropTree("d2") }, true, true},
		{"dropAll", func(l *listedDirs) { l.dropAll() }, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l := newNames(newRemoteFakeClock())
			listed(l, "d", "a")
			listed(l, "d/sub", "b")
			listed(l, "", "top.txt")
			tc.act(l)
			if got := isFree(l, "d", "new"); got != tc.wantD {
				t.Errorf("d free = %v, want %v", got, tc.wantD)
			}
			if got := isFree(l, "d/sub", "new"); got != tc.wantSub {
				t.Errorf("d/sub free = %v, want %v", got, tc.wantSub)
			}
		})
	}
}

func TestListedDirs_ListingStraddlingAChange(t *testing.T) {
	tests := []struct {
		name string
		act  func(l *listedDirs)
	}{
		{"change", func(l *listedDirs) { l.changed("d/x", rclonefs.EntryObject) }},
		{"change elsewhere", func(l *listedDirs) { l.changed("z/x", rclonefs.EntryObject) }},
		{"reserve", func(l *listedDirs) { l.reserve("d", blockedNames("x")) }},
		{"drop", func(l *listedDirs) { l.drop("d") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l := newNames(newRemoteFakeClock())
			epoch, at := l.begin()
			tc.act(l)
			l.store("d", epoch, at, blockedNames("a"))
			if isFree(l, "d", "new") {
				t.Error("a listing that a change overlapped was stored")
			}
		})
	}
}

func TestListedDirs_Reserve(t *testing.T) {
	l := newNames(newRemoteFakeClock())
	listed(l, "d", "a")
	l.reserve("d", blockedNames("New.txt"))
	if isFree(l, "d", "new.txt") {
		t.Error("a reserved name is free")
	}
	if !isFree(l, "d", "other.txt") {
		t.Error("reserving one name emptied the record: a batch of moves would each ask Drive")
	}
	l.reserve("unlisted", blockedNames("x")) // no record: nothing to extend
	if len(l.dirs) != 1 {
		t.Errorf("reserve made a record: %d folders", len(l.dirs))
	}
}

func TestListedDirs_Bounds(t *testing.T) {
	many := func(n int, prefix string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s%d", prefix, i)
		}
		return out
	}
	t.Run("folder count: least recently used goes", func(t *testing.T) {
		l := newNames(newRemoteFakeClock())
		for i := 0; i < maxListedDirs; i++ {
			listed(l, fmt.Sprintf("d%d", i), "a")
		}
		isFree(l, "d0", "x") // d0 is now the most recently used
		listed(l, "extra", "a")
		if len(l.dirs) != maxListedDirs {
			t.Fatalf("%d folders held, want %d", len(l.dirs), maxListedDirs)
		}
		if !isFree(l, "d0", "x") || isFree(l, "d1", "x") || !isFree(l, "extra", "x") {
			t.Error("eviction did not follow least recent use")
		}
	})
	t.Run("a folder over the name limit is not held", func(t *testing.T) {
		l := newNames(newRemoteFakeClock())
		listed(l, "big", many(maxDirNames+1, "f")...)
		if isFree(l, "big", "x") {
			t.Error("an over-large folder was held")
		}
		listed(l, "ok", many(maxDirNames, "f")...)
		if !isFree(l, "ok", "x") {
			t.Error("a folder at the limit was not held")
		}
	})
	t.Run("total names", func(t *testing.T) {
		l := newNames(newRemoteFakeClock())
		for i := 0; i < 10; i++ {
			listed(l, fmt.Sprintf("d%d", i), many(maxDirNames, fmt.Sprintf("n%d-", i))...)
			if l.total > maxListedNames {
				t.Fatalf("%d names held, limit %d", l.total, maxListedNames)
			}
		}
		if !isFree(l, "d9", "x") {
			t.Error("the newest folder was evicted instead of an old one")
		}
		if isFree(l, "d0", "x") {
			t.Error("the oldest folder was kept past the total limit")
		}
	})
	t.Run("a long name is not held", func(t *testing.T) {
		l := newNames(newRemoteFakeClock())
		listed(l, "d", strings.Repeat("x", maxNameLen+1))
		if isFree(l, "d", "y") {
			t.Error("a folder with a name over the limit was held")
		}
	})
	t.Run("reserve overflow drops the record", func(t *testing.T) {
		l := newNames(newRemoteFakeClock())
		listed(l, "d", many(maxDirNames, "f")...)
		l.reserve("d", blockedNames("one-more"))
		if isFree(l, "d", "x") || l.total != 0 {
			t.Errorf("a full record kept growing: %d names", l.total)
		}
	})
	t.Run("total stays exact", func(t *testing.T) {
		l := newNames(newRemoteFakeClock())
		listed(l, "d", "a", "b")
		listed(l, "d", "c") // replaces
		l.reserve("d", blockedNames("e"))
		l.drop("d")
		if l.total != 0 || l.lru.Len() != 0 {
			t.Errorf("total = %d, lru = %d after dropping everything", l.total, l.lru.Len())
		}
	})
}

func TestListedDirs_Nil(t *testing.T) {
	var l *listedDirs
	epoch, at := l.begin()
	l.store("d", epoch, at, []string{"a"})
	l.reserve("d", []string{"a"})
	l.drop("d")
	l.dropTree("d")
	l.dropAll()
	l.changed("d/x", rclonefs.EntryObject)
	if _, ok := l.freeIn("d", []string{"x"}); ok {
		t.Error("a nil record set answered free")
	}
}

func TestSplitPath_Cases(t *testing.T) {
	tests := []struct{ in, dir, name string }{
		{"a", "", "a"},
		{"d/a", "d", "a"},
		{"d/e/a", "d/e", "a"},
		{"", "", ""},
	}
	for _, tc := range tests {
		if d, n := splitPath(tc.in); d != tc.dir || n != tc.name {
			t.Errorf("splitPath(%q) = %q, %q; want %q, %q", tc.in, d, n, tc.dir, tc.name)
		}
	}
}
