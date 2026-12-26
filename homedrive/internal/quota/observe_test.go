package quota

import (
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/rcloneclient"
)

func TestNewConfig_Cases(t *testing.T) {
	tests := []struct {
		name       string
		warn, stop float64
		wantWarn   float64
		wantStop   float64
		wantHyst   float64
	}{
		{"unset_takes_defaults", 0, 0, 90, 99, 94},
		{"explicit", 80, 95, 80, 95, 90},
		{"only_stop", 0, 90, 90, 90, 85},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewConfig(tt.warn, tt.stop, true)
			if c.WarnPct != tt.wantWarn || c.StopPushPct != tt.wantStop || c.HysteresisPct != tt.wantHyst || !c.DryRun {
				t.Errorf("got %+v", c)
			}
		})
	}
}

func newObserveMonitor(now *time.Time) (*Monitor, *mockPublisher, *mockPushController) {
	pub := &mockPublisher{}
	push := &mockPushController{}
	cfg := NewConfig(0, 0, false)
	cfg.Now = func() time.Time { return *now }
	return NewMonitor(nil, pub, push, cfg, nil), pub, push
}

func TestMonitor_ObserveThresholdsAndHysteresis(t *testing.T) {
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	mon, pub, push := newObserveMonitor(&now)

	steps := []struct {
		name      string
		used      int64
		wantState State
		wantPause bool
		wantEvent string
	}{
		{"below_warn", 50, StateNormal, false, ""},
		{"warn", 91, StateWarned, false, "quota.warning"},
		{"stop", 99, StateBlocked, true, "quota.exhausted"},
		{"still_blocked_above_hysteresis", 95, StateBlocked, true, ""},
		{"resume_below_hysteresis", 93, StateWarned, false, "quota.warning"},
	}
	for _, st := range steps {
		pub.Reset()
		now = now.Add(5 * time.Minute)
		mon.Observe(rcloneclient.Quota{Used: st.used, Total: 100})
		snap := mon.State()
		if snap.State != st.wantState || push.IsPaused() != st.wantPause {
			t.Fatalf("%s: state=%s paused=%v, want %s/%v", st.name, snap.State, push.IsPaused(), st.wantState, st.wantPause)
		}
		if !snap.LastPoll.Equal(now) {
			t.Errorf("%s: last poll %v, want injected clock %v", st.name, snap.LastPoll, now)
		}
		ev := pub.Events()
		switch {
		case st.wantEvent == "" && len(ev) != 0:
			t.Fatalf("%s: unexpected events %+v", st.name, ev)
		case st.wantEvent != "" && (len(ev) != 1 || ev[0].Payload["type"] != st.wantEvent):
			t.Fatalf("%s: events %+v, want %s", st.name, ev, st.wantEvent)
		}
	}
}

func TestMonitor_UnlimitedQuotaNeverBlocks(t *testing.T) {
	now := time.Now()
	mon, _, push := newObserveMonitor(&now)
	mon.Observe(rcloneclient.Quota{Used: 1 << 40, Total: -1})
	if mon.State().State != StateNormal || push.IsPaused() {
		t.Errorf("unlimited quota blocked pushes: %+v", mon.State())
	}
}

func TestMonitor_NoteExhaustedForcesBlockUntilReadingRecovers(t *testing.T) {
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	mon, pub, push := newObserveMonitor(&now)
	mon.Observe(rcloneclient.Quota{Used: 50, Total: 100}) // stale, low reading

	mon.NoteExhausted()
	if mon.State().State != StateBlocked || !push.IsPaused() {
		t.Fatalf("not blocked after upload refusal: %+v", mon.State())
	}
	ev := pub.Events()
	if len(ev) != 1 || ev[0].Payload["type"] != "quota.exhausted" {
		t.Fatalf("events %+v, want one quota.exhausted", ev)
	}

	mon.NoteExhausted() // already blocked: no second event, no second pause
	if len(pub.Events()) != 1 || push.PauseCount() != 1 {
		t.Errorf("repeat NoteExhausted not idempotent: events=%d pauses=%d", len(pub.Events()), push.PauseCount())
	}

	mon.Observe(rcloneclient.Quota{Used: 50, Total: 100})
	if mon.State().State != StateNormal || push.IsPaused() {
		t.Errorf("not resumed on recovered reading: %+v", mon.State())
	}
}

func TestMonitor_DryRunNeverPauses(t *testing.T) {
	push := &mockPushController{}
	cfg := NewConfig(0, 0, true)
	mon := NewMonitor(nil, nil, push, cfg, nil)
	mon.Observe(rcloneclient.Quota{Used: 100, Total: 100})
	mon.NoteExhausted()
	if push.IsPaused() {
		t.Error("dry-run paused push")
	}
}
