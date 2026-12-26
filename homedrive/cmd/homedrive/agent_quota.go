// agent_quota.go wires quota push throttling (PLAN.md §14 Phase 10, issue
// #337): the quota monitor reads the same 5-minute Drive quota refresh that
// feeds quota_used_pct, and drives the syncer's QuotaGate.
package main

import (
	"github.com/asnowfix/home-drive/homedrive/internal/quota"
	"github.com/asnowfix/home-drive/homedrive/internal/rcloneclient"
	"github.com/asnowfix/home-drive/homedrive/internal/syncer"
)

// buildQuota creates the quota monitor and connects it to the push gate
// (a.quotaGate, already given to the push syncer) and to bisync. An upload
// Drive refuses for quota (syncer.ErrQuotaExhausted) pauses pushes at once
// through the gate's hook, without waiting for the next reading.
func (a *Agent) buildQuota(pub syncer.Publisher) {
	cfg := quota.NewConfig(a.cfg.Quota.WarnPct, a.cfg.Quota.StopPushPct, a.cfg.DryRun)
	a.quotaMon = quota.NewMonitor(a.rfs, pub, a.quotaGate, cfg, a.log)
	a.quotaGate.OnExhausted(a.quotaMon.NoteExhausted)
	a.bisync.SetQuotaGate(a.quotaGate)
}

// observeQuota feeds one Drive quota reading to the monitor. It is called by
// refreshQuota, so Drive is asked once per refresh interval.
func (a *Agent) observeQuota(q rcloneclient.Quota) {
	if a.quotaMon != nil {
		a.quotaMon.Observe(q)
	}
}

// quotaBlocked reports whether pushes are paused for quota (the status
// state "quota_blocked").
func (a *Agent) quotaBlocked() bool {
	return a.quotaGate.PushPaused()
}
