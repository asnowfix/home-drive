package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"regexp"
	"strings"

	rclonefs "github.com/rclone/rclone/fs"
)

// Google files as link files (issue #302, desktop-mode.md section 1).
//
// rclone exports a Google-native file (Doc, Sheet, ...) as a file of size -1,
// which the VFS treats as empty. With the Drive option export_formats=link.html
// (see withLinkExport) it is instead a small HTML redirect to the document,
// named "<name>.link.html", of known size. The Drive backend reports that
// object with the MIME type application/x-link-html, not the Google type, and
// keeps no other trace of the type, so GuardFs recovers it from the redirect
// URL (linkSuffix) and shows the file as "<name>.gdoc.html", ".gsheet.html"...
// Everything else the VFS does with that file maps back to the ".link.html"
// name the backend knows (NewObject, Move).
//
// What the user can do with such a file follows Google's own desktop client:
// rename and move act on the Google file, delete sends it to the Drive trash,
// and writing content (or creating a file under one of these suffixes) is
// refused, since Drive cannot turn bytes into a Google document.

const (
	// linkExt is the name rclone gives a link export, and linkMime its type.
	linkExt  = ".link.html"
	linkMime = "application/x-link-html"

	// linkExportOption is the connection-string option that makes the Drive
	// backend export Google files as link files.
	linkExportOption = "export_formats=link.html"

	// linkProbeMax bounds what is read of a link file to find its URL (the
	// redirect is about 300 bytes; the title can make it longer).
	linkProbeMax = 8 << 10
)

// googleSuffixes are the names a Google file is shown under, by type. The
// last one is for every other type.
var googleSuffixes = []string{
	".gdoc.html", ".gsheet.html", ".gslides.html", ".gdraw.html",
	".gform.html", ".gsite.html", ".gmap.html", ".glink.html",
}

const fallbackSuffix = ".glink.html"

var (
	// errLinkReadOnly is returned for a content write to a link file.
	errLinkReadOnly = fmt.Errorf("desktop: a Google file shown as a link cannot be written to, only renamed, moved or deleted: %w",
		rclonefs.ErrorPermissionDenied)
	// errLinkName is returned for a create or move that would give an
	// ordinary file one of the suffixes reserved for Google files.
	errLinkName = fmt.Errorf("desktop: names ending in %s are reserved for Google files: %w",
		strings.Join(googleSuffixes, ", "), rclonefs.ErrorPermissionDenied)
	// errLinkRename is returned for a rename of a link file that changes its
	// suffix: the suffix is the Google type, which cannot change.
	errLinkRename = fmt.Errorf("desktop: a Google file shown as a link keeps its suffix when renamed or moved: %w",
		rclonefs.ErrorPermissionDenied)
)

// withLinkExport adds the link export option to a named remote ("gdrive:",
// "gdrive:folder"); anything else (a local path, an on-the-fly ":backend:"
// remote, a remote that already sets export_formats) is returned unchanged.
// A connection-string option wins over the config file and the environment,
// and applies to this remote only: NAS mode never calls it.
func withLinkExport(remote string) string {
	name, rest, ok := strings.Cut(remote, ":")
	if !ok || name == "" || strings.ContainsAny(name, "/\\'\"") || strings.Contains(name, "export_formats=") {
		return remote
	}
	return name + "," + linkExportOption + ":" + rest
}

// reservedSuffix returns the Google suffix name ends with, or "".
func reservedSuffix(name string) string {
	for _, s := range googleSuffixes {
		if strings.HasSuffix(name, s) {
			return s
		}
	}
	return ""
}

// isLinkObject reports whether o is a link export made by the Drive backend.
// A real file whose name ends in ".link.html" has its own MIME type.
func isLinkObject(ctx context.Context, o rclonefs.Object) bool {
	m, ok := o.(rclonefs.MimeTyper)
	return ok && strings.HasSuffix(o.Remote(), linkExt) && m.MimeType(ctx) == linkMime
}

var linkURLRe = regexp.MustCompile(`url=([^"'\s>]+)`)

// suffixForURL maps the URL of a Google file to the suffix it is shown with.
func suffixForURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return fallbackSuffix
	}
	seg := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	switch u.Hostname() {
	case "docs.google.com":
		switch seg[0] {
		case "document":
			return ".gdoc.html"
		case "spreadsheets":
			return ".gsheet.html"
		case "presentation":
			return ".gslides.html"
		case "drawings":
			return ".gdraw.html"
		case "forms":
			return ".gform.html"
		}
	case "sites.google.com":
		return ".gsite.html"
	case "google.com", "www.google.com":
		if len(seg) > 1 && seg[0] == "maps" && seg[1] == "d" {
			return ".gmap.html"
		}
	}
	return fallbackSuffix
}

// linkSuffix returns the suffix of the link file o. The backend keeps the
// content in memory, so reading it makes no Drive call (and bypasses the
// bounded wrapper, which would only add a deadline and breaker accounting).
// Any failure gives the generic suffix.
func linkSuffix(ctx context.Context, o rclonefs.Object) string {
	rc, err := unwrapBounded(o).Open(ctx)
	if err != nil {
		slog.Debug("could not read a link file", "op", "gdoc", "path", o.Remote(), "error", err)
		return fallbackSuffix
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(io.LimitReader(rc, linkProbeMax))
	if err != nil {
		return fallbackSuffix
	}
	m := linkURLRe.FindSubmatch(b)
	if m == nil {
		return fallbackSuffix
	}
	return suffixForURL(string(m[1]))
}

// shownName is the name a link file with Drive name remote is shown under.
func shownName(remote, suffix string) string {
	return strings.TrimSuffix(remote, linkExt) + suffix
}

// driveName is the name the backend knows for the shown name of a link file.
func driveName(shown, suffix string) string {
	return strings.TrimSuffix(shown, suffix) + linkExt
}

// mapEntries wraps the objects of a listing and renames the link files.
//
// A link file whose shown name is the name of an ordinary file in the same
// batch is not allowed to shadow it: it falls back to its ".link.html" name,
// and if that is taken too it is left out with a warning. The ordinary file
// always keeps its name. A batch is a whole directory for List, which is what
// the VFS uses; ListR batches are only checked against themselves.
func (g *GuardFs) mapEntries(ctx context.Context, entries rclonefs.DirEntries) rclonefs.DirEntries {
	taken := make(map[string]bool, len(entries))
	for _, e := range entries {
		if o, ok := e.(rclonefs.Object); ok && !isLinkObject(ctx, o) {
			taken[o.Remote()] = true
		}
	}
	out := make(rclonefs.DirEntries, 0, len(entries))
	for _, e := range entries {
		o, ok := e.(rclonefs.Object)
		if !ok {
			out = append(out, e)
			continue
		}
		if !isLinkObject(ctx, o) {
			out = append(out, g.wrap(o))
			continue
		}
		if w := g.linkEntry(ctx, o, taken); w != nil {
			out = append(out, w)
		}
	}
	return out
}

// linkEntry returns link file o under its shown name, or nil when no name is
// free for it.
func (g *GuardFs) linkEntry(ctx context.Context, o rclonefs.Object, taken map[string]bool) rclonefs.Object {
	shown := shownName(o.Remote(), linkSuffix(ctx, o))
	if taken[shown] {
		fallback := o.Remote()
		if taken[fallback] {
			slog.Warn("a Google file is hidden: an ordinary file has each name it could be shown under",
				"op", "gdoc", "path", o.Remote(), "shadowed_by", shown)
			return nil
		}
		slog.Warn("a Google file is shown under its .link.html name: an ordinary file has its usual name",
			"op", "gdoc", "path", fallback, "shadowed_by", shown)
		shown = fallback
	}
	taken[shown] = true
	return &guardObject{g: g, inner: o, shown: shown}
}

// newLinkOrFile is NewObject for a name that ends in a Google suffix or in
// ".link.html". An ordinary file with the exact name wins, like in listings;
// otherwise the link file whose Drive name is the stem. The bool is false
// when name is not such a name.
func (g *GuardFs) newLinkOrFile(ctx context.Context, name string) (rclonefs.Object, bool, error) {
	suffix := reservedSuffix(name)
	if suffix == "" && !strings.HasSuffix(name, linkExt) {
		return nil, false, nil
	}
	o, err := g.remote.NewObject(ctx, name)
	if err == nil && !isLinkObject(ctx, o) {
		return g.wrap(o), true, nil
	}
	if suffix != "" && errors.Is(err, rclonefs.ErrorObjectNotFound) {
		// The backend only finds a link file by its ".link.html" name.
		if o, err = g.remote.NewObject(ctx, driveName(name, suffix)); err == nil &&
			(!isLinkObject(ctx, o) || linkSuffix(ctx, o) != suffix) {
			return nil, true, rclonefs.ErrorObjectNotFound
		}
	}
	if err != nil {
		return nil, true, err
	}
	return &guardObject{g: g, inner: o, shown: name}, true, nil
}

// linkMoveTarget returns the name the backend knows for destination dst of a
// move of the link file src, or an error when the move is refused: a rename
// may not change the suffix, which is the Google type (and the backend would
// refuse a name without ".link.html" anyway).
func linkMoveTarget(src *guardObject, dst string) (string, error) {
	suffix := reservedSuffix(src.shown)
	if suffix == "" {
		suffix = linkExt // shown under its backend name (see linkEntry)
	}
	if !strings.HasSuffix(dst, suffix) || strings.TrimSuffix(dst, suffix) == "" {
		return "", errLinkRename
	}
	return driveName(dst, suffix), nil
}

// linkObjectOf returns o as a guardObject standing for a link file, or nil.
func linkObjectOf(o rclonefs.Object) *guardObject {
	if w, ok := o.(*guardObject); ok && w.shown != "" {
		return w
	}
	return nil
}
