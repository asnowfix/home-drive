package main

import (
	"strings"
	"testing"
)

func TestToMountRelative_Cases(t *testing.T) {
	roots := []string{"/home/u/HomeDrive", "/data/u/HomeDrive"}
	tests := []struct {
		name, arg, want string
		wantErr         string
	}{
		{name: "file", arg: "/home/u/HomeDrive/Docs/a.odt", want: "Docs/a.odt"},
		{name: "root", arg: "/home/u/HomeDrive", want: ""},
		{name: "root trailing slash", arg: "/home/u/HomeDrive/", want: ""},
		{name: "resolved root", arg: "/data/u/HomeDrive/Photos", want: "Photos"},
		{name: "dot segments cleaned", arg: "/home/u/HomeDrive/a/./b/../c", want: "a/c"},
		{name: "dotdot escapes", arg: "/home/u/HomeDrive/../x", wantErr: "not under"},
		{name: "sibling prefix", arg: "/home/u/HomeDrive2/a", wantErr: "not under"},
		{name: "outside", arg: "/etc/passwd", wantErr: "not under"},
		{name: "relative", arg: "Docs/a", wantErr: "not an absolute path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := toMountRelative(tt.arg, roots...)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
