// ctl_render.go renders the human-readable (text) form of `ctl status`.
package main

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	httpctl "github.com/asnowfix/home-drive/homedrive/internal/http"
	"github.com/asnowfix/home-drive/homedrive/pkg/homedrive"
)

// throughputWindows is the row order of the window table.
var throughputWindows = []string{
	homedrive.Window1m, homedrive.Window5m, homedrive.Window1h,
	homedrive.Window24h, homedrive.Window7d,
}

// noData is shown instead of a rate when nothing moved in that direction.
const noData = "no data"

// writeStatusText writes a short, indented, YAML-like summary followed by
// the sliding-window table and the guard notices.
func writeStatusText(w io.Writer, info httpctl.StatusInfo) error {
	var b strings.Builder
	fmt.Fprintf(&b, "state: %s\n", info.State)
	fmt.Fprintf(&b, "version: %s\n", info.Version)
	fmt.Fprintf(&b, "uptime: %s\n", (time.Duration(info.UptimeSeconds) * time.Second).String())
	fmt.Fprintf(&b, "dry_run: %t\n", info.DryRun)
	fmt.Fprintf(&b, "quota_used_pct: %d\n", info.QuotaUsedPct)
	b.WriteString("queue:\n")
	fmt.Fprintf(&b, "  pending_up: %d\n", info.PendingUp)
	fmt.Fprintf(&b, "  pending_down: %d\n", info.PendingDown)
	b.WriteString("last:\n")
	fmt.Fprintf(&b, "  push: %s\n", orNever(info.LastPush))
	fmt.Fprintf(&b, "  pull: %s\n", orNever(info.LastPull))
	fmt.Fprintf(&b, "conflicts_24h: %d\n", info.Conflicts24h)
	if err := writeThroughputText(&b, info.Throughput); err != nil {
		return err
	}
	writeNoticesText(&b, info)
	_, err := io.WriteString(w, b.String())
	return err
}

func orNever(s string) string {
	if s == "" {
		return "never"
	}
	return s
}

// writeThroughputText appends the window table: one row per window.
func writeThroughputText(b *strings.Builder, tp map[string]homedrive.Throughput) error {
	if len(tp) == 0 {
		b.WriteString("throughput: not reported by this agent\n")
		return nil
	}
	b.WriteString("throughput:\n")
	tw := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "  WINDOW\tCOVERED\tUP\tUP FILES\tUP RATE\tDOWN\tDOWN FILES\tDOWN RATE")
	for _, name := range throughputWindows {
		v, ok := tp[name]
		if !ok {
			continue
		}
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%d\t%s\t%s\t%d\t%s\n", name,
			(time.Duration(v.CoveredS) * time.Second).String(),
			humanBytes(v.BytesUp), v.FilesUp, humanRate(v.RateUpBps),
			humanBytes(v.BytesDown), v.FilesDown, humanRate(v.RateDownBps))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("ctl: render status: %w", err)
	}
	return nil
}

// writeNoticesText appends the two guard notices, when active.
func writeNoticesText(b *strings.Builder, info httpctl.StatusInfo) {
	if blk := info.BisyncDeleteBlocked; blk != nil {
		fmt.Fprintf(b, "notice: bisync deletions blocked by the mass-deletion guard "+
			"(reason %s, planned %d, threshold %d, since %s); "+
			"run `ctl allow-deletes` then `ctl resync` to allow them once\n",
			blk.Reason, blk.Planned, blk.Threshold, blk.Since)
	}
	if blk := info.LocalRootBlocked; blk != nil {
		fmt.Fprintf(b, "notice: pulls, pushes and bisync paused: local_root is not the synced tree "+
			"(reason %s, since %s%s); they resume by themselves once it is back\n",
			blk.Reason, blk.Since, detailSuffix(blk.Detail))
	}
}

func detailSuffix(detail string) string {
	if detail == "" {
		return ""
	}
	return ", detail " + detail
}

// humanBytes formats n in binary units (B, KiB, MiB, GiB, TiB).
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}

// humanRate formats a bytes-per-second rate; nil means no data.
func humanRate(r *float64) string {
	if r == nil {
		return noData
	}
	if *r < 1024 {
		return fmt.Sprintf("%.2f B/s", *r)
	}
	return humanBytes(int64(*r)) + "/s"
}
