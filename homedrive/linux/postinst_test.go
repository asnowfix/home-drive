package linux

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stubScript stands in for every external command postinst.sh calls. It
// records "<name> <argv>" in $STUB_LOG and fails when the argv contains
// $STUB_FAIL (so one case can fail one call). loginctl prints $STUB_USERS,
// and `systemctl is-active` fails for a user manager listed in $STUB_INACTIVE.
// Only shell builtins: the test PATH holds nothing but the stubs.
const stubScript = `#!/bin/sh
name=${0##*/}
echo "$name $*" >> "$STUB_LOG"
if [ -n "$STUB_FAIL" ]; then
	case "$*" in *"$STUB_FAIL"*) exit 1 ;; esac
fi
case "$name $*" in
	"loginctl "*) printf '%s' "$STUB_USERS" ;;
	"systemctl is-active"*)
		case " $STUB_INACTIVE " in *" ${3} "*) exit 1 ;; esac ;;
esac
exit 0
`

// runPostinst runs postinst.sh under sh with PATH set to a directory of
// stubs, so the real systemctl, sysctl, runuser and loginctl can never run.
// It returns the recorded calls, stderr and the script's exit error.
func runPostinst(t *testing.T, users, inactive, fail string, args ...string) (calls []string, stderr string, err error) {
	t.Helper()
	sh, lookErr := exec.LookPath("sh")
	if lookErr != nil {
		t.Skip("sh not found")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if mkErr := os.Mkdir(bin, 0o700); mkErr != nil {
		t.Fatal(mkErr)
	}
	for _, n := range []string{"systemctl", "sysctl", "runuser", "loginctl", "nautilus"} {
		if wErr := os.WriteFile(filepath.Join(bin, n), []byte(stubScript), 0o700); wErr != nil {
			t.Fatal(wErr)
		}
	}
	log := filepath.Join(dir, "calls.log")
	script, absErr := filepath.Abs("postinst.sh")
	if absErr != nil {
		t.Fatal(absErr)
	}
	cmd := exec.Command(sh, append([]string{script}, args...)...) //nolint:gosec // the package's own script, stubs only on PATH
	cmd.Env = []string{
		"PATH=" + bin, "STUB_LOG=" + log, "STUB_USERS=" + users,
		"STUB_INACTIVE=" + inactive, "STUB_FAIL=" + fail,
	}
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	err = cmd.Run()
	if b, rErr := os.ReadFile(log); rErr == nil {
		calls = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	return calls, errBuf.String(), err
}

const (
	callSysctl  = "sysctl --system"
	callReload  = "systemctl daemon-reload"
	callNAS     = "systemctl try-restart homedrive@*.service"
	callList    = "loginctl list-users --no-legend"
	desktopUnit = "homedrive-desktop.service"
)

func userCalls(uid, user string) []string {
	return []string{
		"systemctl is-active --quiet user@" + uid + ".service",
		"runuser -u " + user + " -- env XDG_RUNTIME_DIR=/run/user/" + uid +
			" systemctl --user daemon-reload",
		"runuser -u " + user + " -- env XDG_RUNTIME_DIR=/run/user/" + uid +
			" systemctl --user try-restart " + desktopUnit,
	}
}

func TestPostinst_Calls(t *testing.T) {
	base := []string{callSysctl, callReload, callNAS, callList}
	tests := []struct {
		name     string
		users    string
		inactive string
		args     []string
		want     []string
	}{
		{"NoUsers", "", "", []string{"configure"}, base},
		{"NoArgument", "", "", nil, base},
		{"OneRunningManager", "1000 alice\n", "", []string{"configure", "1.0"},
			append(append([]string{}, base...), userCalls("1000", "alice")...)},
		{"TwoManagersOneStopped", "  1000 alice\n1001 bob\n", "user@1001.service", []string{"configure"},
			append(append([]string{}, base...), append(userCalls("1000", "alice"),
				"systemctl is-active --quiet user@1001.service")...)},
		{"AbortUpgradeRestartsNothing", "1000 alice\n", "", []string{"abort-upgrade", "1.0"},
			[]string{callSysctl, callReload}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls, stderr, err := runPostinst(t, tc.users, tc.inactive, "", tc.args...)
			if err != nil {
				t.Fatalf("postinst failed: %v\n%s", err, stderr)
			}
			if strings.Join(calls, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(tc.want, "\n"))
			}
			if strings.Contains(strings.Join(calls, "\n"), "nautilus") {
				t.Error("postinst touched nautilus")
			}
		})
	}
}

func TestPostinst_FailedRestartWarns(t *testing.T) {
	tests := []struct {
		name     string
		fail     string
		wantWarn string
		wantUser bool // the desktop restart is still attempted
	}{
		{"NASUnits", "try-restart homedrive@", "could not restart the homedrive system services", true},
		{"DesktopUnit", "--user try-restart", "could not restart homedrive-desktop.service for alice", true},
		{"UserReload", "--user daemon-reload", "could not reload the systemd user manager of alice", true},
		{"UserManagerCheck", "is-active", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls, stderr, err := runPostinst(t, "1000 alice\n", "", tc.fail, "configure")
			if err != nil {
				t.Fatalf("a failed restart must not fail the postinst: %v\n%s", err, stderr)
			}
			if tc.wantWarn != "" && !strings.Contains(stderr, tc.wantWarn) {
				t.Errorf("stderr lacks %q:\n%s", tc.wantWarn, stderr)
			}
			ran := strings.Contains(strings.Join(calls, "\n"), "runuser -u alice")
			if ran != tc.wantUser {
				t.Errorf("desktop restart attempted = %v, want %v\n%s", ran, tc.wantUser, strings.Join(calls, "\n"))
			}
		})
	}
}
