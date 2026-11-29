// ctl_status.go implements `homedrive ctl status`: it fetches GET /status
// and writes the document to stdout as text, json or yaml. The document
// never goes through the logger (slog stays on stderr for diagnostics of
// the command itself), so it can be piped.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	httpctl "github.com/asnowfix/home-drive/homedrive/internal/http"
)

// Output formats of `ctl status`.
const (
	formatText = "text"
	formatJSON = "json"
	formatYAML = "yaml"
)

// isTerminal reports whether w is a terminal. It is a variable so tests
// never depend on a real TTY. It uses the stdlib character-device check
// rather than a terminal library, to avoid a new direct dependency.
var isTerminal = func(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// resolveStatusFormat picks the output format: an explicit --format wins,
// else text on a terminal and json otherwise. An unknown value is an error.
func resolveStatusFormat(flag string, tty bool) (string, error) {
	switch flag {
	case "":
		if tty {
			return formatText, nil
		}
		return formatJSON, nil
	case formatText, formatJSON, formatYAML:
		return flag, nil
	}
	return "", fmt.Errorf("ctl: unknown --format %q (want text, json or yaml)", flag)
}

// ctlRunStatus calls GET /status and writes the agent's state to stdout.
func ctlRunStatus(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	tty := isTerminal(out)
	flag, _ := cmd.Flags().GetString("format")
	format, err := resolveStatusFormat(flag, tty)
	if err != nil {
		return err
	}

	addr, token, cfgTimeout := ctlTarget(ctlConfigPath(cmd))
	timeout := ctlEffectiveTimeout(cmd, cfgTimeout)

	var info httpctl.StatusInfo
	if err := ctlDo(cmd.Context(), http.MethodGet, addr, token, timeout, "/status", &info); err != nil {
		return err
	}
	return writeStatus(out, info, format, tty)
}

// writeStatus renders info in the given format.
func writeStatus(w io.Writer, info httpctl.StatusInfo, format string, tty bool) error {
	switch format {
	case formatJSON:
		return writeStatusJSON(w, info, tty)
	case formatYAML:
		return writeStatusYAML(w, info)
	}
	return writeStatusText(w, info)
}

// writeStatusJSON writes the /status document. It is indented on a
// terminal and a single compact line otherwise (one document per line, so
// it composes with jq and line-oriented tools).
func writeStatusJSON(w io.Writer, info httpctl.StatusInfo, tty bool) error {
	enc := json.NewEncoder(w)
	if tty {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(info); err != nil {
		return fmt.Errorf("ctl: encode status: %w", err)
	}
	return nil
}

// writeStatusYAML writes the same document as YAML with the JSON field
// names and order: the JSON form is parsed into a yaml.Node (JSON is
// YAML), then re-emitted in block style.
func writeStatusYAML(w io.Writer, info httpctl.StatusInfo) error {
	data, err := json.Marshal(info)
	if err != nil {
		return fmt.Errorf("ctl: encode status: %w", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("ctl: encode status: %w", err)
	}
	blockStyle(&doc)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return fmt.Errorf("ctl: encode status: %w", err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("ctl: encode status: %w", err)
	}
	_, err = w.Write(buf.Bytes())
	return err
}

// blockStyle clears the flow and quoting styles inherited from the JSON
// input so the encoder picks plain block YAML (it still quotes the strings
// that would otherwise read back as another type).
func blockStyle(n *yaml.Node) {
	n.Style = 0
	for _, c := range n.Content {
		blockStyle(c)
	}
}
