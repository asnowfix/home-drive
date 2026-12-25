package pathfilter

import "testing"

func TestExcluded_Cases(t *testing.T) {
	cases := []struct {
		name     string
		patterns []string
		path     string
		want     bool
	}{
		{"no patterns", nil, "foo.txt", false},
		{"exact match", []string{"foo.txt"}, "foo.txt", true},
		{"no match", []string{"foo.txt"}, "bar.txt", false},
		{"glob star suffix", []string{"*.tmp"}, "scratch.tmp", true},
		{"glob star suffix no match nested", []string{"*.tmp"}, "dir/scratch.tmp", false},
		{"doublestar dir pattern nested file", []string{"**/.git/**"}, ".git/HEAD", true},
		{"doublestar dir itself", []string{"**/.git/**"}, ".git", true},
		{"doublestar deeply nested", []string{"**/.git/**"}, "a/b/.git/config", true},
		{"leading slash stripped", []string{"foo.txt"}, "/foo.txt", true},
		{"unrelated nested path", []string{"**/.git/**"}, "src/main.go", false},
		{"ds_store", []string{"**/.DS_Store"}, "Documents/.DS_Store", true},
		{"vim swap", []string{"**/*.swp"}, "docs/.readme.swp", true},
		{"node_modules", []string{"**/node_modules/**"}, "app/node_modules/lodash/index.js", true},
		{"normal file not excluded", []string{"**/.git/**", "**/*.swp"}, "Documents/notes.md", false},
		{"tilde backup", []string{"**/*~"}, "file.txt~", true},
		{"idea directory", []string{"**/.idea/**"}, "project/.idea/workspace.xml", true},
		{"trash uid dir, no patterns", nil, ".Trash-1000", true},
		{"root marker, no patterns", nil, ".homedrive-root", true},
		{"root marker temp file", nil, ".homedrive-root.tmp", true},
		{"a Drive folder named like the marker", nil, ".homedrive-root/x.txt", true},
		{"nested file of the marker name is a user file", nil, "sub/.homedrive-root", false},
		{"trash uid content, no patterns", nil, ".Trash-1000/files/a.txt", true},
		{"admin trash content", []string{"*.tmp"}, ".Trash/1000/info/a.trashinfo", true},
		{"trash not at root is a normal dir", nil, "docs/.Trash-1000/a.txt", false},
		{"trash lookalike: non-numeric uid", nil, ".Trash-foo/a.txt", false},
		{"trash lookalike: no uid", nil, ".Trash-/a.txt", false},
		{"trash lookalike: prefix only", nil, ".Trashed/a.txt", false},
		{"multiple patterns second matches", []string{"*.tmp", "**/.git/**"}, ".git/HEAD", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Excluded(tc.patterns, tc.path)
			if got != tc.want {
				t.Errorf("Excluded(%v, %q) = %v, want %v", tc.patterns, tc.path, got, tc.want)
			}
		})
	}
}

func TestIsDownloadTemp_Cases(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{".a.txt.homedrive-tmp-123", true},
		{"dir/sub/.a.txt.homedrive-tmp-abc", true},
		{"a.txt", false},
		{"homedrive-tmp-x", false},
		{"a.homedrive-tmp-1", false}, // not hidden
		{".homedrive-tmp-dir/file", false},
	}
	for _, tc := range tests {
		if got := IsDownloadTemp(tc.path); got != tc.want {
			t.Errorf("IsDownloadTemp(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
	if !Excluded(nil, "d/.a.txt.homedrive-tmp-1") {
		t.Error("Excluded must always exclude download temp files")
	}
}
