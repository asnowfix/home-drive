package desktop

import (
	"container/list"
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/status"
)

// Issue codes and operations of the table (design desktop-guardfs.md 5.7).
const (
	codeUploadFailed   = "upload_failed"
	codeDownloadFailed = "download_failed"

	// maxIssues bounds the table; the oldest path is dropped first.
	maxIssues = 1000
	// maxIssueMessage is the longest Message, in bytes.
	maxIssueMessage = 256
)

// Issue is the last failure of a path.
type Issue struct {
	Code    string
	Op      string
	Since   time.Time // first failure of the current streak
	Tries   int       // consecutive failures
	Message string
}

// IssueTable records the last failed transfer per path: an LRU of maxIssues
// paths, so memory stays bounded (at most 1,000 entries of one path and a
// 256 B message). Safe for concurrent use.
type IssueTable struct {
	now    func() time.Time
	onEdit func(path string) // called outside the lock after a change

	mu    sync.Mutex
	order *list.List // front = most recent; values are *issueEntry
	byKey map[string]*list.Element
}

type issueEntry struct {
	path string
	Issue
}

// newIssueTable returns an empty table. now nil selects time.Now; onEdit, when
// set, is told of every Record and every Clear that changed something.
func newIssueTable(now func() time.Time, onEdit func(path string)) *IssueTable {
	if now == nil {
		now = time.Now
	}
	return &IssueTable{now: now, onEdit: onEdit, order: list.New(), byKey: map[string]*list.Element{}}
}

// Record notes a failure of op on path. A failure with the code of the
// current streak extends it (Tries+1, same Since); another code starts a new
// one.
func (t *IssueTable) Record(path, code, op string, err error) {
	msg := issueMessage(err)
	at := t.now()
	t.mu.Lock()
	if el, ok := t.byKey[path]; ok {
		e := el.Value.(*issueEntry)
		if e.Code == code {
			e.Tries++
		} else {
			e.Since, e.Tries = at, 1
		}
		e.Code, e.Op, e.Message = code, op, msg
		t.order.MoveToFront(el)
	} else {
		t.byKey[path] = t.order.PushFront(&issueEntry{path: path, Issue: Issue{Code: code, Op: op, Since: at, Tries: 1, Message: msg}})
		for t.order.Len() > maxIssues {
			old := t.order.Back()
			delete(t.byKey, old.Value.(*issueEntry).path)
			t.order.Remove(old)
		}
	}
	t.mu.Unlock()
	t.edited(path)
}

// Clear forgets path (its next transfer succeeded, or it moved away).
func (t *IssueTable) Clear(path string) {
	t.mu.Lock()
	el, ok := t.byKey[path]
	if ok {
		delete(t.byKey, path)
		t.order.Remove(el)
	}
	t.mu.Unlock()
	if ok {
		t.edited(path)
	}
}

// ClearPrefix forgets dir and every path below it (dir + "/"): the folder was
// moved away or purged, so its entries describe paths that no longer exist.
// onEdit is told of each entry removed.
func (t *IssueTable) ClearPrefix(dir string) {
	var gone []string
	t.mu.Lock()
	for k, el := range t.byKey {
		if k == dir || strings.HasPrefix(k, dir+"/") {
			delete(t.byKey, k)
			t.order.Remove(el)
			gone = append(gone, k)
		}
	}
	t.mu.Unlock()
	for _, k := range gone {
		t.edited(k)
	}
}

// Lookup returns the issue of path. It does not change the LRU order.
func (t *IssueTable) Lookup(path string) (Issue, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if el, ok := t.byKey[path]; ok {
		return el.Value.(*issueEntry).Issue, true
	}
	return Issue{}, false
}

func (t *IssueTable) edited(path string) {
	if t.onEdit != nil {
		t.onEdit(path)
	}
}

// urlQuery matches the query string of a URL inside an error text: it can
// carry an access token or a file ID.
var urlQuery = regexp.MustCompile(`(\w+://[^\s"'?#]*)\?[^\s"'<>)]*`)

// issueMessage is err's text without URL query strings, cut at
// maxIssueMessage bytes on a UTF-8 boundary. It never holds file content.
func issueMessage(err error) string {
	if err == nil {
		return ""
	}
	s := strings.ToValidUTF8(urlQuery.ReplaceAllString(err.Error(), "$1"), "�")
	if len(s) <= maxIssueMessage {
		return s
	}
	n := maxIssueMessage
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// recordable reports whether a failed transfer belongs in the table: not a
// caller cancellation (classifier rule 2), and not an upload that arrived
// before the cache location was known (nothing has failed yet).
func recordable(ctx context.Context, err error) bool {
	return err != nil && classify(ctx, err) != classNeutral && !errors.Is(err, errGuardNotReady)
}

// recordUpload applies the outcome of an upload to the table.
func (g *GuardFs) recordUpload(ctx context.Context, path string, err error) {
	switch {
	case err == nil:
		g.issues.Clear(path)
	case recordable(ctx, err):
		g.issues.Record(path, codeUploadFailed, string(opUpload), err)
	}
}

// recordOpen applies the outcome of a download to the table. An Open refused
// at once with ErrDriveUnreachable is not recorded: during an outage every
// uncached access would create an entry and a feed record, and
// drive.reachable already says why.
func (g *GuardFs) recordOpen(ctx context.Context, path string, err error) {
	switch {
	case err == nil:
		g.issues.Clear(path)
	case errors.Is(err, ErrDriveUnreachable):
	case recordable(ctx, err):
		g.issues.Record(path, codeDownloadFailed, string(opDownload), err)
	}
}

// issueSource adapts the table to status.IssueSource.
type issueSource struct{ t *IssueTable }

// Issue implements status.IssueSource.
func (s issueSource) Issue(path string) (status.Issue, bool) {
	i, ok := s.t.Lookup(path)
	if !ok {
		return status.Issue{}, false
	}
	since := i.Since.UTC().Format(time.RFC3339)
	out := status.Issue{Code: i.Code, Op: i.Op, Since: &since, Tries: i.Tries}
	if i.Message != "" {
		out.Message = &i.Message
	}
	return out, true
}
