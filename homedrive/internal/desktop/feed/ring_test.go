package feed

import (
	"fmt"
	"strings"
	"testing"
)

func TestRing_CountCapAtCapPlusOne(t *testing.T) {
	var r ChangeRing
	for i := 0; i < MaxRecords; i++ {
		r.Push(fmt.Sprintf("f%d", i), KindItem)
	}
	if r.Len() != MaxRecords || r.Overflow() != 0 {
		t.Fatalf("at cap: len=%d overflow=%d", r.Len(), r.Overflow())
	}
	if recs, resync := r.Since(0, MaxRecords); resync || len(recs) != MaxRecords {
		t.Fatalf("at cap, since 0: resync=%v len=%d", resync, len(recs))
	}
	r.Push("one-more", KindItem) // cap + 1 evicts seq 1
	if r.Len() != MaxRecords || r.Overflow() != 1 {
		t.Fatalf("cap+1: len=%d overflow=%d", r.Len(), r.Overflow())
	}
	if recs, resync := r.Since(0, 10); !resync || len(recs) != 0 {
		t.Errorf("since 0 after overflow: resync=%v len=%d, want resync", resync, len(recs))
	}
	recs, resync := r.Since(1, MaxRecords)
	if resync || len(recs) != MaxRecords || recs[0].Seq != 2 || recs[len(recs)-1].Seq != MaxRecords+1 {
		t.Errorf("since 1: resync=%v len=%d", resync, len(recs))
	}
}

func TestRing_ByteCap(t *testing.T) {
	var r ChangeRing
	big := strings.Repeat("a", MaxPathBytes/2)
	r.Push(big, KindItem)
	r.Push(big, KindItem) // exactly the cap
	if r.Len() != 2 || r.Overflow() != 0 {
		t.Fatalf("at byte cap: len=%d overflow=%d", r.Len(), r.Overflow())
	}
	r.Push("x", KindItem) // one byte over: the oldest goes
	if r.Len() != 2 || r.Overflow() != 1 {
		t.Fatalf("byte cap+1: len=%d overflow=%d", r.Len(), r.Overflow())
	}
	if _, resync := r.Since(0, 10); !resync {
		t.Error("since 0 after byte eviction must resync")
	}
}

func TestRing_Since(t *testing.T) {
	var r ChangeRing
	for i := 1; i <= 5; i++ {
		r.Push(fmt.Sprintf("f%d", i), KindItem)
	}
	tests := []struct {
		name       string
		since      uint64
		max        int
		wantFirst  uint64
		wantN      int
		wantResync bool
	}{
		{"All", 0, 10, 1, 5, false},
		{"Tail", 3, 10, 4, 2, false},
		{"UpToDate", 5, 10, 0, 0, false},
		{"Limited", 0, 2, 1, 2, false},
		{"AheadOfRing", 6, 10, 0, 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recs, resync := r.Since(tc.since, tc.max)
			if resync != tc.wantResync || len(recs) != tc.wantN {
				t.Fatalf("resync=%v n=%d, want %v %d", resync, len(recs), tc.wantResync, tc.wantN)
			}
			if tc.wantN > 0 && recs[0].Seq != tc.wantFirst {
				t.Errorf("first seq = %d, want %d", recs[0].Seq, tc.wantFirst)
			}
		})
	}
}

func TestCleanPath_Forms(t *testing.T) {
	tests := map[string]string{
		"a/b": "a/b", "/a/b": "a/b", "a//b/": "a/b", ".": "", "": "", "/": "", "a/./b": "a/b",
	}
	for in, want := range tests {
		if got := cleanPath(in); got != want {
			t.Errorf("cleanPath(%q) = %q, want %q", in, got, want)
		}
	}
}
