package desktop

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestGuardFs_LocalChangesKickPins: what the VFS does through GuardFs when
// the user creates, edits, copies or moves something is reported to the
// pinner (#328); a failed call and an unwired GuardFs report nothing.
func TestGuardFs_LocalChangesKickPins(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		do   func(g *GuardFs, f *fakeDriveFs) error
		fail string // remote operation made to fail
		want []string
	}{
		{"create (Put)", func(g *GuardFs, _ *fakeDriveFs) error {
			_, err := g.Put(ctx, strings.NewReader("x"), srcInfo("Docs/new.txt", t0))
			return err
		}, "", []string{"Docs/new.txt"}},
		{"write (Update)", func(g *GuardFs, f *fakeDriveFs) error {
			f.seed("Docs/a.txt", "old", t0)
			o, err := g.NewObject(ctx, "Docs/a.txt")
			if err != nil {
				return err
			}
			return o.Update(ctx, strings.NewReader("newer"), srcInfo("Docs/a.txt", t0.Add(time.Hour)))
		}, "", []string{"Docs/a.txt"}},
		{"move a file in", func(g *GuardFs, f *fakeDriveFs) error {
			f.seed("Other/a.txt", "x", t0)
			o, err := g.NewObject(ctx, "Other/a.txt")
			if err != nil {
				return err
			}
			_, err = g.Features().Move(ctx, o, "Docs/a.txt")
			return err
		}, "", []string{"Docs/a.txt"}},
		{"copy a file in", func(g *GuardFs, f *fakeDriveFs) error {
			f.seed("Other/a.txt", "x", t0)
			o, err := g.NewObject(ctx, "Other/a.txt")
			if err != nil {
				return err
			}
			_, err = g.Features().Copy(ctx, o, "Docs/c.txt")
			return err
		}, "", []string{"Docs/c.txt"}},
		{"move a folder in", func(g *GuardFs, f *fakeDriveFs) error {
			f.seed("Other/dir/x.txt", "x", t0)
			return g.Features().DirMove(ctx, g, "Other/dir", "Docs/dir")
		}, "", []string{"Docs/dir"}},
		{"failed Put", func(g *GuardFs, _ *fakeDriveFs) error {
			_, err := g.Put(ctx, strings.NewReader("x"), srcInfo("Docs/new.txt", t0))
			if err == nil {
				t.Error("Put succeeded although the remote failed")
			}
			return nil
		}, "Put", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, f := newGuard(t)
			var log []string
			spy := &pinsSpy{log: &log}
			g.SetPins(spy)
			if tt.fail != "" {
				f.fail(tt.fail, errors.New("boom"))
			}
			if err := tt.do(g, f); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(spy.paths, tt.want) {
				t.Errorf("pinner notified for %v, want %v", spy.paths, tt.want)
			}
		})
	}
	t.Run("pins not wired", func(t *testing.T) {
		g, _ := newGuard(t)
		if _, err := g.Put(ctx, strings.NewReader("x"), srcInfo("Docs/new.txt", t0)); err != nil {
			t.Fatal(err)
		}
	})
}
