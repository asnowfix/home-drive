// toplevel.go implements the short commands `homedrive pin`, `unpin` and
// `status` (#326). They call the same code as `homedrive ctl desktop ...`
// and `homedrive ctl status`, which stay as they are, and add three things:
// paths relative to the current directory, a list of the pinned folders
// when pin or unpin gets no path, and a mode switch for status (the desktop
// agent's mount summary when one runs, the NAS sync agent's status
// otherwise).
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// completionTimeout bounds the agent call made for shell completion, so a
// dead agent never stalls the shell.
const completionTimeout = 2 * time.Second

// addDesktopFlags registers the flags the desktop client reads. format is
// the --format default.
func addDesktopFlags(c *cobra.Command, format, formatHelp string) {
	c.Flags().String("runtime-dir", "",
		"desktop runtime directory holding desktop.json (default: $HOMEDRIVE_RUNTIME_DIR, else $XDG_RUNTIME_DIR/home-drive, or <state dir>/run if unset)")
	c.Flags().String("format", format, formatHelp)
	c.Flags().Duration("timeout", 0, "timeout of the call to the agent (default: 10s, 30s for pin)")
}

func newPinCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "pin [PATH...]",
		Short: "Keep files or folders cached for offline use; with no PATH, list the pinned folders",
		Long: "Pin files or folders under the HomeDrive mount so the desktop agent keeps them " +
			"cached for offline use. Paths may be relative to the current directory. With no " +
			"PATH, list the pinned folders with their sizes and the total against the pin limit. " +
			"Needs the desktop agent (`homedrive mount`); same as `homedrive ctl desktop pin`.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return asCLIError(runTopPin(cmd, args, "pin"))
		},
	}
	addDesktopFlags(c, formatText, "output format: text or json")
	return c
}

func newUnpinCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "unpin [PATH...]",
		Short: "Stop keeping files or folders pinned; with no PATH, list the pinned folders",
		Long: "Unpin files or folders under the HomeDrive mount. Paths may be relative to the " +
			"current directory. With no PATH, list the pinned folders, as `homedrive pin` does. " +
			"Needs the desktop agent (`homedrive mount`); same as `homedrive ctl desktop unpin`.",
		ValidArgsFunction: completePinnedRoots,
		RunE: func(cmd *cobra.Command, args []string) error {
			return asCLIError(runTopPin(cmd, args, "unpin"))
		},
	}
	addDesktopFlags(c, formatText, "output format: text or json")
	return c
}

func newStatusCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "status [PATH...]",
		Short: "Show the agent's status, or the pin, cache and transfer state of paths",
		Long: "With no PATH: when a desktop agent (`homedrive mount`) runs, show its mount " +
			"summary (as `homedrive ctl desktop mount`); otherwise show the sync agent's status " +
			"(as `homedrive ctl status`, which stays). With PATHs, show the pin, cache and " +
			"transfer state of each (desktop agent only, as `homedrive ctl desktop status`); " +
			"paths may be relative to the current directory.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return asCLIError(runTopStatus(cmd, args))
		},
	}
	addDesktopFlags(c, "",
		"output format: text or json; yaml too for the sync agent (default: text, or for the sync agent json when stdout is not a terminal)")
	c.Flags().String("config", defaultConfigPath(),
		"path to config file (used to find the sync agent's control endpoint)")
	return c
}

// runTopPin pins or unpins args, or lists the pins when there are none.
func runTopPin(cmd *cobra.Command, args []string, verb string) error {
	if len(args) == 0 {
		return explainNoDesktop(ctlDesktopPins(cmd), verb)
	}
	abs, err := absArgs(args)
	if err != nil {
		return err
	}
	return explainNoDesktop(ctlDesktopPin(cmd, abs, verb), verb)
}

// runTopStatus dispatches status by argument count and by which agent runs.
func runTopStatus(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		abs, err := absArgs(args)
		if err != nil {
			return err
		}
		return explainNoDesktop(ctlDesktopStatus(cmd, abs), "status")
	}
	present, err := desktopPresent(cmd)
	if err != nil {
		return err
	}
	if present {
		return ctlDesktopMount(cmd)
	}
	return ctlRunStatus(cmd)
}

// desktopPresent reports whether a desktop agent's discovery file exists.
func desktopPresent(cmd *cobra.Command) (bool, error) {
	env, err := desktopEnvFunc()
	if err != nil {
		return false, fmt.Errorf("ctl: %w", err)
	}
	flag, _ := cmd.Flags().GetString("runtime-dir")
	_, err = readDiscovery(desktopRuntimeDir(flag, env))
	if errors.Is(err, errNoDesktopAgent) {
		return false, nil
	}
	return err == nil, err
}

// explainNoDesktop turns "no desktop agent" into an explanation of why the
// command needs one; other errors pass through.
func explainNoDesktop(err error, verb string) error {
	if !errors.Is(err, errNoDesktopAgent) {
		return err
	}
	hint := "In NAS mode (`homedrive run`) every file is already on local disk, so there is nothing to pin."
	if verb == "status" {
		hint = "Without a PATH, `homedrive status` shows the sync agent's status."
	}
	return fmt.Errorf("`homedrive %s` needs the desktop agent (`homedrive mount`): %w\n%s", verb, err, hint)
}

// absArgs makes every argument absolute against the current directory.
func absArgs(args []string) ([]string, error) {
	out := make([]string, 0, len(args))
	for _, a := range args {
		p, err := filepath.Abs(a)
		if err != nil {
			return nil, fmt.Errorf("ctl: resolve %q: %w", a, err)
		}
		out = append(out, p)
	}
	return out, nil
}

// pinsList is the GET /v1/pins body.
type pinsList struct {
	Pins []struct {
		Path  string `json:"path"`
		Bytes int64  `json:"bytes"`
	} `json:"pins"`
	PinnedBytes int64 `json:"pinned_bytes"`
	PinLimit    int64 `json:"pin_limit_bytes"`
}

// fetchPins calls GET /v1/pins. An agent older than the endpoint answers
// 404 not_found; that becomes an upgrade hint.
func fetchPins(cmd *cobra.Command, c *desktopClient) (json.RawMessage, error) {
	var raw json.RawMessage
	err := c.do(cmd.Context(), http.MethodGet, "/v1/pins", nil, &raw)
	var ae *apiError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound && ae.Code == "not_found" {
		return nil, fmt.Errorf("ctl: this desktop agent cannot list pins (it predates GET /v1/pins); " +
			"upgrade homedrive and restart `homedrive mount`")
	}
	return raw, err
}

// ctlDesktopPins lists the pinned roots.
func ctlDesktopPins(cmd *cobra.Command) error {
	c, format, err := desktopSetup(cmd, desktopTimeout)
	if err != nil {
		return err
	}
	raw, err := fetchPins(cmd, c)
	if err != nil {
		return err
	}
	if format == formatJSON {
		return writeRawJSON(cmd.OutOrStdout(), raw)
	}
	var l pinsList
	if err := json.Unmarshal(raw, &l); err != nil {
		return fmt.Errorf("ctl: decode pins: %w", err)
	}
	return writePinsText(cmd.OutOrStdout(), c.disc.MountPoint, l)
}

// writePinsText prints one line per pinned root, then the total.
func writePinsText(w io.Writer, mount string, l pinsList) error {
	var b strings.Builder
	if len(l.Pins) == 0 {
		b.WriteString("no pinned folders\n")
	}
	for _, p := range l.Pins {
		fmt.Fprintf(&b, "%10s  %s\n", humanBytes(p.Bytes), filepath.Join(mount, filepath.FromSlash(p.Path)))
	}
	line := fmt.Sprintf("pinned total: %s", humanBytes(l.PinnedBytes))
	if l.PinLimit > 0 {
		line += fmt.Sprintf(" of %s limit", humanBytes(l.PinLimit))
	}
	b.WriteString(line + "\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// completePinnedRoots offers the pinned roots, as absolute paths, to the
// shell. Any failure offers nothing rather than an error.
func completePinnedRoots(cmd *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
	env, err := desktopEnvFunc()
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	c, err := newDesktopClient(cmd, env, completionTimeout)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	raw, err := fetchPins(cmd, c)
	var l pinsList
	if err != nil || json.Unmarshal(raw, &l) != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	out := make([]string, 0, len(l.Pins))
	for _, p := range l.Pins {
		out = append(out, filepath.Join(c.disc.MountPoint, filepath.FromSlash(p.Path)))
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}
