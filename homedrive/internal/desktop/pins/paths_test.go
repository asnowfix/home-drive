package pins

import "testing"

func TestCleanPath_Cases(t *testing.T) {
	long := "a"
	for i := 1; i < MaxDepth+1; i++ {
		long += "/a"
	}
	tests := []struct {
		in, want string
		ok       bool
	}{
		{"Docs", "Docs", true}, {"Docs/a b/é", "Docs/a b/é", true}, {"Docs//", "Docs", true},
		{"", "", false}, {"/", "", false}, {"/abs", "", false}, {"a//b", "", false}, {"a/./b", "", false},
		{"a/../b", "", false}, {"a\x00b", "", false}, {"a\nb", "", false}, {"\xff", "", false},
		{long, "", false}, {long[:len(long)-2], long[:len(long)-2], true},
	}
	for _, tc := range tests {
		got, err := CleanPath(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("CleanPath(%q) = %q, %v", tc.in, got, err)
		}
	}
}
