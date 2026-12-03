#!/bin/sh
set -e
# homedrive-nautilus: runs as root, so it must not touch user processes.
# Nautilus cannot reload extensions; the user restarts it.
echo "Restart Files to load the HomeDrive extension: nautilus -q"

# Refresh the hicolor cache so the new emblems resolve right away. The
# icon-cache dpkg trigger covers most hosts; this is best effort.
if command -v gtk-update-icon-cache >/dev/null 2>&1 && [ -d /usr/share/icons/hicolor ]; then
	gtk-update-icon-cache -q -t -f /usr/share/icons/hicolor || true
fi
