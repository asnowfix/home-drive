// ctl_desktop_cmds.go wires the `homedrive ctl desktop` subcommands.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop"
)

// desktopEnvFunc builds the environment used to find the runtime directory;
// tests replace it.
var desktopEnvFunc = desktop.OSEnv

func newCtlDesktopCmd() *cobra.Command {
	d := &cobra.Command{
		Use:   "desktop",
		Short: "Query and pin files on the desktop agent (homedrive mount)",
		Long: "Talk to the desktop agent over its Unix control socket, found through " +
			"<runtime_dir>/desktop.json. The runtime directory is --runtime-dir, else " +
			"$HOMEDRIVE_RUNTIME_DIR, else $XDG_RUNTIME_DIR/home-drive (or " +
			"<state dir>/run when XDG_RUNTIME_DIR is unset). Paths must be " +
			"absolute and under the mount point.",
	}
	d.PersistentFlags().String("runtime-dir", "",
		"desktop runtime directory holding desktop.json (default: $HOMEDRIVE_RUNTIME_DIR, else $XDG_RUNTIME_DIR/home-drive, or <state dir>/run if unset)")
	d.PersistentFlags().String("format", "text", "output format: text or json")

	d.AddCommand(&cobra.Command{
		Use:   "mount",
		Short: "Show the mount document (GET /v1/mount)",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return asCLIError(ctlDesktopMount(cmd)) },
	})
	d.AddCommand(&cobra.Command{
		Use:   "status PATH...",
		Short: "Show pin, cache and transfer state of paths (POST /v1/status)",
		Args:  cobra.MinimumNArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return asCLIError(ctlDesktopStatus(cmd, args)) },
	})
	d.AddCommand(&cobra.Command{
		Use:   "pin PATH...",
		Short: "Keep files or folders cached for offline use (POST /v1/pin)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return asCLIError(ctlDesktopPin(cmd, args, "pin"))
		},
	})
	d.AddCommand(&cobra.Command{
		Use:   "unpin PATH...",
		Short: "Stop keeping files or folders pinned (POST /v1/unpin)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return asCLIError(ctlDesktopPin(cmd, args, "unpin"))
		},
	})
	return d
}

// desktopSetup resolves the client and the output format for cmd.
func desktopSetup(cmd *cobra.Command, def time.Duration) (*desktopClient, string, error) {
	format, _ := cmd.Flags().GetString("format")
	if format == "" {
		format = formatText
	}
	if format != formatText && format != formatJSON {
		return nil, "", fmt.Errorf("ctl: unknown --format %q (want text or json)", format)
	}
	env, err := desktopEnvFunc()
	if err != nil {
		return nil, "", fmt.Errorf("ctl: %w", err)
	}
	c, err := newDesktopClient(cmd, env, def)
	return c, format, err
}

// writeRawJSON prints a response body as one compact line.
func writeRawJSON(w io.Writer, raw json.RawMessage) error {
	var buf json.RawMessage
	if err := json.Unmarshal(raw, &buf); err != nil {
		return fmt.Errorf("ctl: invalid response: %w", err)
	}
	_, err := fmt.Fprintf(w, "%s\n", buf)
	return err
}

func ctlDesktopMount(cmd *cobra.Command) error {
	c, format, err := desktopSetup(cmd, desktopTimeout)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if err := c.do(cmd.Context(), http.MethodGet, "/v1/mount", nil, &raw); err != nil {
		return err
	}
	if format == formatJSON {
		return writeRawJSON(cmd.OutOrStdout(), raw)
	}
	var m mountDoc
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("ctl: decode mount document: %w", err)
	}
	return writeMountText(cmd.OutOrStdout(), m)
}

func ctlDesktopStatus(cmd *cobra.Command, args []string) error {
	c, format, err := desktopSetup(cmd, desktopTimeout)
	if err != nil {
		return err
	}
	rel, err := toMountRelativeAll(args, c.disc.MountPoint, c.disc.MountPointResolved)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	req := map[string][]string{"paths": rel}
	if err := c.do(cmd.Context(), http.MethodPost, "/v1/status", req, &raw); err != nil {
		return err
	}
	if format == formatJSON {
		return writeRawJSON(cmd.OutOrStdout(), raw)
	}
	var resp struct {
		Items []statusItem `json:"items"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("ctl: decode status: %w", err)
	}
	return writeStatusItems(cmd.OutOrStdout(), args, resp.Items)
}

// ctlDesktopPin runs pin or unpin; the response lists the affected paths
// under "pinned" or "unpinned".
func ctlDesktopPin(cmd *cobra.Command, args []string, verb string) error {
	def := desktopTimeout
	if verb == "pin" {
		def = desktopPinTimeout
	}
	c, format, err := desktopSetup(cmd, def)
	if err != nil {
		return err
	}
	rel, err := toMountRelativeAll(args, c.disc.MountPoint, c.disc.MountPointResolved)
	if err != nil {
		return err
	}
	for i, p := range rel {
		if p == "" {
			return fmt.Errorf("ctl: cannot %s the mount root %q; %s a folder inside it", verb, args[i], verb)
		}
	}
	var raw json.RawMessage
	req := map[string][]string{"paths": rel}
	if err := c.do(cmd.Context(), http.MethodPost, "/v1/"+verb, req, &raw); err != nil {
		return err
	}
	if format == formatJSON {
		return writeRawJSON(cmd.OutOrStdout(), raw)
	}
	var resp struct {
		Pinned      []string `json:"pinned"`
		Unpinned    []string `json:"unpinned"`
		PinnedBytes int64    `json:"pinned_bytes"`
		PinLimit    int64    `json:"pin_limit_bytes"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("ctl: decode %s response: %w", verb, err)
	}
	done, word := resp.Pinned, "pinned"
	if verb == "unpin" {
		done, word = resp.Unpinned, "unpinned"
	}
	var b strings.Builder
	for _, p := range done {
		fmt.Fprintf(&b, "%s: %s\n", word, filepath.Join(c.disc.MountPoint, filepath.FromSlash(p)))
	}
	line := fmt.Sprintf("pinned total: %s", humanBytes(resp.PinnedBytes))
	if resp.PinLimit > 0 {
		line += fmt.Sprintf(" of %s limit", humanBytes(resp.PinLimit))
	}
	b.WriteString(line + "\n")
	_, err = io.WriteString(cmd.OutOrStdout(), b.String())
	return err
}
