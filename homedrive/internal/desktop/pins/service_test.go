package pins

import (
	"context"
	"reflect"
	"testing"
)

func TestLimitBytes_Floor(t *testing.T) {
	for capBytes, want := range map[int64]int64{0: 0, 7: 5, 10: 8, 256 * gib: 256 * gib * 4 / 5} {
		s := newSvc(t, newFakeFS(nil), capBytes, nil)
		if got := s.LimitBytes(); got != want {
			t.Errorf("limit(%d) = %d, want %d", capBytes, got, want)
		}
	}
}

func TestPinState_Lookup(t *testing.T) {
	s := newSvc(t, newFakeFS(testTree()), 256*gib, nil)
	if _, err := s.Pin(context.Background(), []string{"Docs", "note.txt"}); err != nil {
		t.Fatal(err)
	}
	tests := map[string]State{
		"Docs":            {PinnedSelf, "Docs"},
		"Docs/sub/x.txt":  {PinnedInherited, "Docs"},
		"note.txt":        {PinnedSelf, "note.txt"},
		"Documents":       {},
		"Photos":          {},
		"../Docs":         {},
		"Docs/sub/x.txt/": {PinnedInherited, "Docs"},
	}
	for p, want := range tests {
		if got := s.PinState(p); got != want {
			t.Errorf("PinState(%q) = %+v, want %+v", p, got, want)
		}
	}
	if PinnedSelf.String() != "self" || PinnedInherited.String() != "inherited" || NotPinned.String() != "" {
		t.Error("Kind.String")
	}
}

func TestOnChange_Hook(t *testing.T) {
	type ev struct {
		path    string
		subtree bool
	}
	var got []ev
	s := newSvc(t, newFakeFS(testTree()), 256*gib, nil)
	_, _ = s.Pin(context.Background(), []string{"Docs"}) // no hook set: must not panic
	s.SetOnChange(func(p string, sub bool) { got = append(got, ev{p, sub}) })
	_, _ = s.Pin(context.Background(), []string{"Photos", "Docs/sub"}) // second is a no-op
	_, _ = s.Unpin(context.Background(), []string{"Docs"})
	_, _ = s.Pin(context.Background(), []string{"Video"}) // refused: no event
	want := []ev{{"Photos", true}, {"Docs", true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	s.SetOnChange(nil)
	_, _ = s.Unpin(context.Background(), []string{"Photos"})
}
