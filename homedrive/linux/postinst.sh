#!/bin/sh
set -e
# Per-user config lives at ~/.config/homedrive/config.yaml.
# Per-user state/log dirs are created by systemd at service start
# via StateDirectory=homedrive/%i and LogsDirectory=homedrive/%i.

# The package installs the binary at /usr/bin/homedrive (matching the
# systemd unit's ExecStart=/usr/bin/homedrive run, an absolute path that
# is unaffected by PATH). /usr/local/bin is ordered before /usr/bin in
# the default Debian/Ubuntu PATH, so a stray binary left there by a
# manual dev deploy (e.g. an old `make deploy-pi`) would silently shadow
# this package's binary for any operator running `homedrive`
# interactively -- systemd keeps working, but `homedrive ctl status` or
# a manual `homedrive run` could run the wrong build. Flag it loudly
# rather than fail the install: the package itself is fine either way,
# and failing dpkg's postinst leaves the package half-configured, which
# is worse than the PATH-shadowing risk this is warning about.
if [ -e /usr/local/bin/homedrive ]; then
	echo "ERROR: /usr/local/bin/homedrive exists and will shadow the just-installed /usr/bin/homedrive on PATH." >&2
	echo "        This is usually a stale manual deploy (e.g. 'make deploy-pi'). Remove it with:" >&2
	echo "            sudo rm /usr/local/bin/homedrive" >&2
fi

# Apply inotify sysctl (file already placed by the package).
sysctl --system
systemctl daemon-reload

# Restart the homedrive services that are running (#304). dpkg runs this
# script with "configure" for an install, an upgrade and a downgrade alike,
# and a service started before the package changed keeps running the old
# binary until it is restarted. Other actions (abort-upgrade, ...) must not
# restart anything.
#
# try-restart leaves a stopped or disabled unit stopped, and does nothing for
# a unit that is not loaded. A restart that fails (a unit that will not stop,
# a user manager that vanished) only prints a warning: failing this script
# leaves the package half-configured, the same trade as the check above, and
# the new binary is installed either way.
if [ "${1:-configure}" = configure ]; then
	# NAS mode: system units. The glob matches the loaded instances.
	if ! systemctl try-restart 'homedrive@*.service' homedrive.service; then
		echo "WARNING: could not restart the homedrive system services; restart them by hand:" >&2
		echo "             sudo systemctl try-restart 'homedrive@*.service' homedrive.service" >&2
	fi

	# Desktop mode: the user unit lives in each user's own manager, which a
	# root postinst reaches through runuser with XDG_RUNTIME_DIR set. This is
	# used instead of `systemctl --user -M <user>@`, which needs systemd 248
	# and would fail on older distributions the package can still be
	# installed on. loginctl lists the logged-in and lingering users;
	# user@<uid>.service is the manager itself, so a user without a running
	# manager is skipped. Nautilus (homedrive-nautilus) is not restarted: it
	# cannot reload an extension and `nautilus -q` would close the user's
	# windows (see nautilus-postinst.sh for the hint it prints). Stopping the
	# unit waits for the upload flush, up to 45 s (TimeoutStopSec) per user.
	if command -v loginctl >/dev/null 2>&1; then
		loginctl list-users --no-legend 2>/dev/null | while read -r uid user _; do
			[ -n "$uid" ] && [ -n "$user" ] || continue
			systemctl is-active --quiet "user@$uid.service" || continue
			if ! runuser -u "$user" -- env "XDG_RUNTIME_DIR=/run/user/$uid" \
				systemctl --user try-restart homedrive-desktop.service </dev/null; then
				echo "WARNING: could not restart homedrive-desktop.service for $user; as that user run:" >&2
				echo "             systemctl --user try-restart homedrive-desktop.service" >&2
			fi
		done
	fi
fi
