#!/usr/bin/env python3
"""Install Google's Drive file-type icons for homedrive link files, for one user.

The homedrive package gives each link-file suffix its own MIME type
(application/x-homedrive-gdoc, ...; homedrive/linux/homedrive.xml) with a
generic office icon. This script downloads Google's own type icons from the
Drive icon service and stores them under the user's icon directory, named
after those MIME types, so file managers show them instead.

The icons are Google trademarks. They are fetched on the user's machine for
that user's own desktop and are never committed to this repository or shipped
in a package.

Usage:
    python3 -I google-icons.py install [--theme NAME]
    python3 -I google-icons.py remove

GTK looks an icon name up theme by theme (the current theme, then the themes
it inherits, hicolor last) and tries every name of a file type inside one
theme before moving to the next. A specific icon placed in the user's hicolor
folder therefore loses to the generic office icon of the current theme. The
icons go instead into the user copy of the first theme in the chain that has
mimetypes folders (for example ~/.local/share/icons/Yaru/256x256/mimetypes).
After switching icon theme, run install again.
"""

import argparse
import configparser
import os
import shutil
import struct
import subprocess
import sys
import tempfile
import urllib.request
from pathlib import Path

# link-file suffix -> Google Drive type (application/vnd.google-apps.<type>).
# .glink.html (any other Google type) keeps the HTML icon.
TYPES = {
    "gdoc": "document",
    "gsheet": "spreadsheet",
    "gslides": "presentation",
    "gdraw": "drawing",
    "gform": "form",
    "gsite": "site",
    "gmap": "map",
}
SIZES = (16, 32, 48, 64, 128, 256)  # the sizes the Drive icon service serves
URL = "https://drive-thirdparty.googleusercontent.com/{size}/type/application/vnd.google-apps.{kind}"
ICON_PREFIX = "application-x-homedrive-"
MAX_BYTES = 256 * 1024
PNG_MAGIC = b"\x89PNG\r\n\x1a\n"


def data_home() -> Path:
    env = os.environ.get("XDG_DATA_HOME")
    return Path(env) if env else Path(os.path.expanduser("~")) / ".local" / "share"


def icon_bases() -> list[Path]:
    """Icon theme search path, in GTK's order."""
    dirs = os.environ.get("XDG_DATA_DIRS") or "/usr/local/share:/usr/share"
    bases = [data_home() / "icons", Path(os.path.expanduser("~")) / ".icons"]
    bases += [Path(d) / "icons" for d in dirs.split(":") if d]
    return bases


def current_theme() -> str:
    gs = shutil.which("gsettings")
    if gs:
        out = subprocess.run(
            [gs, "get", "org.gnome.desktop.interface", "icon-theme"],
            capture_output=True, text=True, encoding="utf-8", check=False,
        )
        name = out.stdout.strip().strip("'\"")
        if out.returncode == 0 and name:
            return name
    return "hicolor"


def read_index(theme: str) -> configparser.SectionProxy | None:
    for base in icon_bases():
        index = base / theme / "index.theme"
        if index.is_file():
            cp = configparser.ConfigParser(interpolation=None, strict=False)
            cp.optionxform = str
            try:
                cp.read(index, encoding="utf-8")
            except configparser.Error:
                return None
            if cp.has_section("Icon Theme"):
                return cp["Icon Theme"]
    return None


def target_theme(start: str) -> tuple[str, list[int]]:
    """First theme in the inheritance chain with NxN/mimetypes folders, and its sizes."""
    queue, seen = [start], set()
    while queue:
        theme = queue.pop(0)
        if theme in seen:
            continue
        seen.add(theme)
        index = read_index(theme)
        if index is None:
            continue
        dirs = {d.strip() for d in index.get("Directories", "").split(",")}
        sizes = [s for s in SIZES if f"{s}x{s}/mimetypes" in dirs]
        if sizes:
            return theme, sizes
        queue += [t.strip() for t in index.get("Inherits", "").split(",") if t.strip()]
    return "hicolor", list(SIZES)


def fetch_png(url: str, size: int) -> bytes:
    req = urllib.request.Request(url, headers={"User-Agent": "homedrive-google-icons"})
    with urllib.request.urlopen(req, timeout=20) as resp:  # noqa: S310 (fixed https URL)
        data = resp.read(MAX_BYTES + 1)
    if len(data) > MAX_BYTES or not data.startswith(PNG_MAGIC) or data[12:16] != b"IHDR":
        raise ValueError(f"not a small PNG: {url}")
    width, height = struct.unpack(">II", data[16:24])
    if (width, height) != (size, size):
        raise ValueError(f"{url}: {width}x{height}, expected {size}x{size}")
    return data


def write_atomic(path: Path, data: bytes) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(dir=path.parent, prefix=".tmp-")
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(data)
        os.chmod(tmp, 0o644)
        os.replace(tmp, path)
    except BaseException:
        Path(tmp).unlink(missing_ok=True)
        raise


def refresh_cache(theme_dir: Path) -> None:
    """A stale icon-theme.cache in the user folder would hide new files."""
    if not (theme_dir / "icon-theme.cache").exists():
        return
    tool = shutil.which("gtk-update-icon-cache") or shutil.which("gtk4-update-icon-cache")
    if tool:
        subprocess.run([tool, "-f", "-t", "-q", str(theme_dir)], check=False)
    else:
        print(f"warning: {theme_dir}/icon-theme.cache may be stale; remove it", file=sys.stderr)


def install(theme_arg: str | None) -> int:
    theme, sizes = target_theme(theme_arg or current_theme())
    theme_dir = data_home() / "icons" / theme
    failed = 0
    for suffix, kind in TYPES.items():
        for size in sizes:
            dest = theme_dir / f"{size}x{size}" / "mimetypes" / f"{ICON_PREFIX}{suffix}.png"
            try:
                write_atomic(dest, fetch_png(URL.format(size=size, kind=kind), size))
            except (OSError, ValueError) as err:
                failed += 1
                print(f"error: {suffix} {size}px: {err}", file=sys.stderr)
    refresh_cache(theme_dir)
    print(f"installed {len(TYPES) * len(sizes) - failed} icons in {theme_dir} "
          f"(sizes {', '.join(map(str, sizes))})")
    print("Refresh Files (F5), or run `nautilus -q`, to see them.")
    return 1 if failed else 0


def remove() -> int:
    root = data_home() / "icons"
    removed = 0
    for path in root.glob(f"*/*/mimetypes/{ICON_PREFIX}*.png"):
        path.unlink()
        removed += 1
        refresh_cache(path.parents[2])
    print(f"removed {removed} icons from {root}")
    return 0


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    sub = ap.add_subparsers(dest="cmd", required=True)
    inst = sub.add_parser("install", help="download the icons for the current icon theme")
    inst.add_argument("--theme", help="icon theme to install for (default: the GNOME setting)")
    sub.add_parser("remove", help="delete the icons this script installed")
    args = ap.parse_args()
    return install(args.theme) if args.cmd == "install" else remove()


if __name__ == "__main__":
    sys.exit(main())
