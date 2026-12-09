//go:build linux

package desktop

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"
)

func mi(mp, fstype string) string {
	return fmt.Sprintf("36 25 0:40 / %s rw,nosuid - %s homedrive rw,user_id=1000\n", mp, fstype)
}

// fsErr mimics the *PathError os.Stat returns around an errno.
type fsErr struct{ errno syscall.Errno }

func (e *fsErr) Error() string { return "stat: " + e.errno.Error() }
func (e *fsErr) Unwrap() error { return e.errno }

func TestRecoverStaleMount_Cases(t *testing.T) {
	boom := errors.New("fusermount: busy")
	enotconn := func(string) error { return &fsErr{syscall.ENOTCONN} }
	const fuse = "fuse.rclone"
	tests := []struct {
		name      string
		info      string
		path      string
		stat      func(string) error
		unmountEr error
		want      bool
		wantErr   error
		wantCalls int
	}{
		{name: "Recovers", info: mi("/h/mnt", fuse), path: "/h/mnt", stat: enotconn, want: true, wantCalls: 1},
		{name: "EscapedPath", info: mi(`/h/my\040drive`, fuse), path: "/h/my drive", stat: enotconn, want: true, wantCalls: 1},
		{name: "StackedLastWins", info: mi("/h/mnt", "ext4") + mi("/h/mnt", fuse), path: "/h/mnt", stat: enotconn, want: true, wantCalls: 1},
		{name: "StackedLastWrongType", info: mi("/h/mnt", fuse) + mi("/h/mnt", "fuse.sshfs"), path: "/h/mnt", stat: enotconn},
		{name: "WrongFSType", info: mi("/h/mnt", "fuse.sshfs"), path: "/h/mnt", stat: enotconn},
		{name: "PlainFuseType", info: mi("/h/mnt", "fuse"), path: "/h/mnt", stat: enotconn},
		{name: "MissingEntry", info: mi("/other", fuse), path: "/h/mnt", stat: enotconn},
		{name: "PrefixOnlyNotMatched", info: mi("/h/mnt/sub", fuse), path: "/h/mnt", stat: enotconn},
		{name: "ENOTCONNGoneAtRestat", info: mi("/h/mnt", fuse), path: "/h/mnt", stat: func(string) error { return nil }},
		{name: "OtherStatError", info: mi("/h/mnt", fuse), path: "/h/mnt", stat: func(string) error { return syscall.EACCES }},
		{name: "UnmountFails", info: mi("/h/mnt", fuse), path: "/h/mnt", stat: enotconn, unmountEr: boom, wantErr: boom, wantCalls: 1},
		{name: "MalformedLinesSkipped", info: "garbage\n\n" + mi("/h/mnt", fuse), path: "/h/mnt", stat: enotconn, want: true, wantCalls: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			unmount := func(p string) error { calls = append(calls, p); return tc.unmountEr }
			got, err := recoverStaleMount(tc.path, strings.NewReader(tc.info), tc.stat, unmount)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("recovered = %v, want %v", got, tc.want)
			}
			if len(calls) != tc.wantCalls || (len(calls) == 1 && calls[0] != tc.path) {
				t.Errorf("unmount calls = %v, want %d on %q", calls, tc.wantCalls, tc.path)
			}
		})
	}
}

func TestUnescapeMountinfo_Cases(t *testing.T) {
	tests := []struct{ in, want string }{
		{"/plain", "/plain"},
		{`/a\040b`, "/a b"},
		{`/a\011b\134c`, "/a\tb\\c"},
		{`/trailing\04`, `/trailing\04`},
		{`/bad\9zz`, `/bad\9zz`},
	}
	for _, tc := range tests {
		if got := unescapeMountinfo(tc.in); got != tc.want {
			t.Errorf("unescapeMountinfo(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
