package pins

import "testing"

func TestLimitError_Sentence(t *testing.T) {
	e := &LimitError{Path: "Photos", ItemBytes: 180 * gib, PinnedAfter: 230 * gib, LimitBytes: 205 * gib, CapBytes: 256 * gib}
	want := `"Photos" needs 180 GiB. Pinned items would use 230 GiB, above the pin limit of 205 GiB (80% of the 256 GiB cache).`
	if e.Error() != want {
		t.Errorf("sentence =\n%s\nwant\n%s", e.Error(), want)
	}
	for n, w := range map[int64]string{0: "0 B", 512: "512 B", 1536 << 10: "1.5 MiB", 4*gib + gib/2: "4.5 GiB", 3 << 40: "3 TiB"} {
		if got := FormatBytes(n); got != w {
			t.Errorf("FormatBytes(%d) = %q, want %q", n, got, w)
		}
	}
}
