package main

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/config"
	"github.com/asnowfix/home-drive/homedrive/internal/rcloneclient"
	"github.com/asnowfix/home-drive/homedrive/internal/stats"
	"github.com/asnowfix/home-drive/homedrive/internal/syncer"
	"github.com/asnowfix/home-drive/homedrive/pkg/homedrive"
)

func newQuotaAgent(t *testing.T, remote *fakeRemoteFS, dryRun bool) *Agent {
	t.Helper()
	a := &Agent{
		cfg:       &config.Config{DryRun: dryRun, Quota: config.QuotaConfig{WarnPct: 90, StopPushPct: 99}},
		log:       slog.Default(),
		rfs:       remote,
		stats:     stats.New(stats.Config{}),
		quotaGate: &syncer.QuotaGate{},
	}
	b, _ := syncer.NewBisync(syncer.BisyncOpts{Remote: remote, Mu: &sync.RWMutex{}})
	a.bisync = b
	a.buildQuota(noopPublisher{})
	return a
}

func TestAgent_QuotaThrottle_PausesAndResumesWithRefresh(t *testing.T) {
	remote := newFakeRemoteFS()
	a := newQuotaAgent(t, remote, false)
	ctx := context.Background()
	now := time.Now()

	steps := []struct {
		name      string
		at        time.Duration
		used      int64
		wantBlock bool
		wantState string
	}{
		{"normal", 0, 50, false, homedrive.StateRunning},
		{"warn_keeps_pushing", 6 * time.Minute, 95, false, homedrive.StateRunning},
		{"stop", 12 * time.Minute, 99, true, homedrive.StateQuotaBlocked},
		{"hysteresis_holds", 18 * time.Minute, 96, true, homedrive.StateQuotaBlocked},
		{"resume", 24 * time.Minute, 90, false, homedrive.StateRunning},
	}
	for _, st := range steps {
		remote.quota = rcloneclient.Quota{Used: st.used, Total: 100}
		a.refreshQuota(ctx, now.Add(st.at))
		if got := a.quotaGate.PushPaused(); got != st.wantBlock {
			t.Fatalf("%s: push paused = %v, want %v", st.name, got, st.wantBlock)
		}
		if got := a.stateName(); got != st.wantState {
			t.Fatalf("%s: state = %q, want %q", st.name, got, st.wantState)
		}
	}
}

func TestAgent_QuotaThrottle_StatusReportsBlocked(t *testing.T) {
	a := newQuotaAgent(t, newFakeRemoteFS(), false)
	a.pushEvents = make(chan syncer.Event, 1)
	a.pushRenames = make(chan syncer.DirRename, 1)
	a.startTime = time.Now()

	a.quotaGate.ReportExhausted() // an upload refused with storageQuotaExceeded
	info, err := a.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.State != homedrive.StateQuotaBlocked {
		t.Errorf("state = %q, want %q", info.State, homedrive.StateQuotaBlocked)
	}
	if a.quotaMon.State().State != "quota_blocked" {
		t.Errorf("monitor state = %q, want quota_blocked", a.quotaMon.State().State)
	}
}

func TestAgent_QuotaThrottle_DryRunNeverPauses(t *testing.T) {
	remote := newFakeRemoteFS()
	remote.quota = rcloneclient.Quota{Used: 100, Total: 100}
	a := newQuotaAgent(t, remote, true)
	a.refreshQuota(context.Background(), time.Now())
	if a.quotaGate.PushPaused() {
		t.Error("dry-run paused pushes")
	}
}
