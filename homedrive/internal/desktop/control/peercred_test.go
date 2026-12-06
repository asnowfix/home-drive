package control

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPeerCheck_RejectsOtherUID(t *testing.T) {
	tests := []struct {
		name     string
		check    func(*net.UnixConn) error
		wantOpen bool
	}{
		{"DefaultSameUID", nil, true},
		{"AcceptingFake", func(*net.UnixConn) error { return nil }, true},
		{"OtherUIDFake", func(*net.UnixConn) error { return ErrPeerRejected }, false},
		{"OtherUIDViaSameUserCheck", sameUserCheck(os.Getuid() + 1), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, c, _ := startServer(t, func(o *Options) { o.PeerCheck = tc.check })
			resp, err := c.Get("http://agent/healthz")
			if resp != nil {
				_ = resp.Body.Close()
			}
			if tc.wantOpen && err != nil {
				t.Fatalf("same-UID request failed: %v", err)
			}
			if !tc.wantOpen && err == nil {
				t.Fatal("a rejected peer must have its connection closed")
			}
		})
	}
}

func TestPeerUID_SameProcess(t *testing.T) {
	sock := filepath.Join(privateDir(t), "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		c, err := net.Dial("unix", sock)
		if err == nil {
			defer func() { _ = c.Close() }()
			time.Sleep(200 * time.Millisecond)
		}
	}()
	c, err := ln.(*net.UnixListener).AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := sameUserCheck(os.Getuid())(c); err != nil {
		t.Errorf("same-UID check failed: %v", err)
	}
}
