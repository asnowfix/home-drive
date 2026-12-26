// ctl_desktop.go implements `homedrive ctl desktop ...`: the same control
// CLI, aimed at the desktop agent (`homedrive mount`) instead of the NAS
// HTTP server. The agent is found through the discovery file
// <runtime_dir>/desktop.json and spoken to as HTTP/1.1 over the Unix socket
// it names (design nautilus-extension.md sections 6.2 and 6.6).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
)

// envRuntimeDir overrides the runtime directory; the --runtime-dir flag
// wins over it.
const envRuntimeDir = "HOMEDRIVE_RUNTIME_DIR"

// Default timeouts of the desktop subcommands. A pin sizes the folder on
// Drive and the agent allows itself 20 s, so the client waits longer.
const (
	desktopTimeout    = 10 * time.Second
	desktopPinTimeout = 30 * time.Second
)

// maxDesktopBody caps what the client reads from the agent.
const maxDesktopBody = 8 << 20

// errNoDesktopAgent means the discovery file is absent: no desktop agent
// runs for this runtime directory (on a NAS-mode host, none ever does).
var errNoDesktopAgent = errors.New("no desktop agent found")

// desktopClient talks to one desktop agent.
type desktopClient struct {
	http    *http.Client
	timeout time.Duration
	disc    control.Discovery
}

// desktopRuntimeDir resolves the runtime directory: --runtime-dir, then
// HOMEDRIVE_RUNTIME_DIR, then desktop.Env.RuntimeDir().
func desktopRuntimeDir(flag string, env desktop.Env) string {
	if flag != "" {
		return flag
	}
	if v := env.Getenv(envRuntimeDir); v != "" {
		return v
	}
	return env.RuntimeDir()
}

// readDiscovery loads <dir>/desktop.json.
func readDiscovery(dir string) (control.Discovery, error) {
	var d control.Discovery
	path := filepath.Join(dir, control.DiscoveryName)
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return d, fmt.Errorf("ctl: %w: %s does not exist "+
			"(is `homedrive mount` running? use --runtime-dir or %s for a non-default runtime directory)",
			errNoDesktopAgent, path, envRuntimeDir)
	}
	if err != nil {
		return d, fmt.Errorf("ctl: read %s: %w", path, err)
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return d, fmt.Errorf("ctl: parse %s: %w", path, err)
	}
	if d.Socket == "" {
		d.Socket = filepath.Join(dir, control.SocketName)
	}
	return d, nil
}

// newDesktopClient discovers the agent for cmd. def is the timeout used
// when --timeout is not given.
func newDesktopClient(cmd *cobra.Command, env desktop.Env, def time.Duration) (*desktopClient, error) {
	flag, _ := cmd.Flags().GetString("runtime-dir")
	disc, err := readDiscovery(desktopRuntimeDir(flag, env))
	if err != nil {
		return nil, err
	}
	timeout := def
	if cmd.Flags().Changed("timeout") {
		if t, err := cmd.Flags().GetDuration("timeout"); err == nil && t > 0 {
			timeout = t
		}
	}
	sock := disc.Socket
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
		DisableKeepAlives: true,
	}
	return &desktopClient{http: &http.Client{Transport: tr}, timeout: timeout, disc: disc}, nil
}

// cliError marks an error meant for the user as is: main prints it to stderr
// as plain text instead of a JSON log line, so multi-line refusals stay
// readable. Only `ctl desktop` returns it.
type cliError struct{ err error }

func (e *cliError) Error() string { return e.err.Error() }
func (e *cliError) Unwrap() error { return e.err }

// asCLIError wraps a non-nil err in a *cliError.
func asCLIError(err error) error {
	if err == nil {
		return nil
	}
	return &cliError{err: err}
}

// apiError is the agent's error body (design 6.6.1 and the pin contract).
// Raw keeps the whole body so the renderer can read the extra fields.
type apiError struct {
	Status int
	Code   string `json:"code"`
	Msg    string `json:"error"`
	Raw    map[string]json.RawMessage
}

func (e *apiError) Error() string { return renderAPIError(e) }

// do sends one request and decodes a 2xx body into out. A non-2xx answer
// becomes an *apiError; a dead socket becomes a plain "is the agent
// running" error.
func (c *desktopClient) do(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("ctl: encode request: %w", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://homedrive"+path, body)
	if err != nil {
		return fmt.Errorf("ctl: build request: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("ctl: desktop agent at %s did not answer (is `homedrive mount` running?): %w", c.disc.Socket, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDesktopBody))
	if err != nil {
		return fmt.Errorf("ctl: read response from %s: %w", path, err)
	}
	if resp.StatusCode >= 300 {
		ae := &apiError{Status: resp.StatusCode}
		_ = json.Unmarshal(data, ae)
		_ = json.Unmarshal(data, &ae.Raw)
		return ae
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("ctl: decode response from %s: %w", path, err)
	}
	return nil
}
