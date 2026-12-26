// Package quota implements quota-aware push throttling for homedrive.
//
// A Monitor turns quota readings into states (normal -> warned -> blocked)
// based on configurable thresholds with hysteresis to prevent flapping.
// Push is paused through a PushController when quota is exhausted; pull
// continues unaffected.
//
// cmd/homedrive wires it (PLAN.md §14 Phase 10, issue #337): the agent's
// existing 5-minute quota refresh feeds each reading to Observe (so Drive is
// asked once, and the same reading backs quota_used_pct in the status),
// the syncer's QuotaGate is the PushController, and an upload refused with
// a Drive storageQuotaExceeded error calls NoteExhausted. Run/Poll remain
// for callers without such a refresh loop.
package quota

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/rcloneclient"
)

// RemoteFS is the subset of the rclone client interface needed by the
// quota monitor: the one Quota method of rcloneclient.RemoteFS, declared
// here as a small consumer-side interface so tests need no full remote.
type RemoteFS interface {
	Quota(ctx context.Context) (rcloneclient.Quota, error)
}

// Publisher is the subset of the MQTT publisher interface needed to emit
// quota warning and exhaustion events. Defined locally so this package
// compiles independently of internal/mqtt. Same issue #51 judgment call
// as RemoteFS above: a strict two-method subset of mqtt.Publisher using
// only primitive types, so there is no struct-shape drift risk in
// keeping it narrow.
type Publisher interface {
	PublishJSON(topic string, payload any) error
	Topic(parts ...string) string
}

// PushController allows the quota monitor to pause and resume push
// workers without depending on the syncer package directly.
type PushController interface {
	PausePush()
	ResumePush()
}

// State represents the current quota state of the monitor.
type State string

const (
	// StateNormal means quota usage is below the warning threshold.
	StateNormal State = "normal"
	// StateWarned means quota usage is above warn_pct but below stop_push_pct.
	StateWarned State = "warned"
	// StateBlocked means quota usage is at or above stop_push_pct; pushes are paused.
	StateBlocked State = "quota_blocked"
)

// Config holds the quota monitor's tunable parameters.
type Config struct {
	// PollInterval is how often to poll Quota(). Default 5 minutes.
	PollInterval time.Duration
	// WarnPct is the usage percentage above which a warning event is emitted.
	// Default 90.
	WarnPct float64
	// StopPushPct is the usage percentage at or above which push workers are
	// paused. Default 99.
	StopPushPct float64
	// HysteresisPct is the percentage below StopPushPct at which pushes
	// resume after being blocked. Default is StopPushPct - 5 (i.e. 94).
	HysteresisPct float64
	// DryRun when true polls quota and logs transitions but does not
	// actually pause or resume push workers.
	DryRun bool
	// Now is the clock; nil means time.Now. Injectable for tests.
	Now func() time.Time
}

// NewConfig builds the monitor config from the config file thresholds. A
// non-positive value means "not set" and takes the default; hysteresis is
// always stopPushPct - 5.
func NewConfig(warnPct, stopPushPct float64, dryRun bool) Config {
	cfg := DefaultConfig()
	if stopPushPct > 0 {
		cfg.StopPushPct = stopPushPct
	}
	if warnPct > 0 {
		cfg.WarnPct = warnPct
	}
	cfg.HysteresisPct = cfg.StopPushPct - 5
	cfg.DryRun = dryRun
	return cfg
}

// DefaultConfig returns the default quota configuration per PLAN.md.
func DefaultConfig() Config {
	return Config{
		PollInterval:  5 * time.Minute,
		WarnPct:       90,
		StopPushPct:   99,
		HysteresisPct: 94,
		DryRun:        false,
	}
}

// Snapshot is a point-in-time view of the quota monitor's state, exposed
// to the /status HTTP endpoint.
type Snapshot struct {
	State       State     `json:"state"`
	UsedBytes   int64     `json:"used_bytes"`
	TotalBytes  int64     `json:"total_bytes"`
	UsedPercent float64   `json:"used_percent"`
	LastPoll    time.Time `json:"last_poll"`
	LastError   string    `json:"last_error,omitempty"`
}

// Monitor polls the remote filesystem quota and manages push throttling.
type Monitor struct {
	remote RemoteFS
	pub    Publisher
	push   PushController
	cfg    Config
	log    *slog.Logger

	mu        sync.RWMutex
	state     State
	lastQuota rcloneclient.Quota
	lastPoll  time.Time
	lastErr   error
}

// NewMonitor creates a quota monitor. The publisher and push controller
// may be nil if the features are not wired yet (events and pause/resume
// are skipped gracefully).
func NewMonitor(remote RemoteFS, pub Publisher, push PushController, cfg Config, log *slog.Logger) *Monitor {
	if log == nil {
		log = slog.Default()
	}
	return &Monitor{
		remote: remote,
		pub:    pub,
		push:   push,
		cfg:    cfg,
		log:    log,
		state:  StateNormal,
	}
}

// State returns the current quota state snapshot.
func (m *Monitor) State() Snapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	errStr := ""
	if m.lastErr != nil {
		errStr = m.lastErr.Error()
	}
	return Snapshot{
		State:       m.state,
		UsedBytes:   m.lastQuota.Used,
		TotalBytes:  m.lastQuota.Total,
		UsedPercent: m.lastQuota.UsedPercent(),
		LastPoll:    m.lastPoll,
		LastError:   errStr,
	}
}

// Run starts the polling loop. It blocks until the context is cancelled.
func (m *Monitor) Run(ctx context.Context) error {
	// Poll immediately on start, then on the configured interval.
	m.poll(ctx)

	ticker := time.NewTicker(m.cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			m.poll(ctx)
		}
	}
}

// Poll performs a single quota check and state transition. Exported for
// testing; production code should use Run.
func (m *Monitor) Poll(ctx context.Context) {
	m.poll(ctx)
}

func (m *Monitor) poll(ctx context.Context) {
	qi, err := m.remote.Quota(ctx)
	if err != nil {
		m.notePollError(err)
		return
	}
	m.Observe(qi)
}

func (m *Monitor) now() time.Time {
	if m.cfg.Now != nil {
		return m.cfg.Now()
	}
	return time.Now()
}

// notePollError records a failed reading. State is not changed: if push was
// already paused, the monitor stays blocked, since resuming without knowing
// the quota level would be unsafe.
func (m *Monitor) notePollError(err error) {
	m.mu.Lock()
	m.lastPoll = m.now()
	m.lastErr = fmt.Errorf("quota poll failed: %w", err)
	m.mu.Unlock()
	m.log.Error("quota poll failed", "error", err)
}

// Observe applies one quota reading and performs the resulting state
// transition. It is what the agent's shared quota refresh calls.
func (m *Monitor) Observe(qi rcloneclient.Quota) {
	m.mu.Lock()
	m.lastPoll = m.now()
	m.lastErr = nil
	m.lastQuota = qi
	pct := qi.UsedPercent()
	prev := m.state
	next := m.evaluate(pct, prev)
	if next != prev {
		m.state = next
	}
	m.mu.Unlock()

	if next != prev {
		m.applyTransition(prev, next, pct)
	}
}

// NoteExhausted forces the blocked state when an upload was refused for lack
// of Drive storage (HTTP 403 storageQuotaExceeded), whatever the last reading
// said (for example a stale one). It is a no-op when already blocked. The
// next reading below the hysteresis threshold resumes pushes.
func (m *Monitor) NoteExhausted() {
	m.mu.Lock()
	prev := m.state
	if prev == StateBlocked {
		m.mu.Unlock()
		return
	}
	m.state = StateBlocked
	pct := m.lastQuota.UsedPercent()
	m.mu.Unlock()
	m.applyTransition(prev, StateBlocked, pct)
}

// evaluate determines the next state given the current usage percentage
// and previous state. It implements the hysteresis logic: once blocked,
// the monitor stays blocked until usage drops below HysteresisPct.
func (m *Monitor) evaluate(pct float64, prev State) State {
	switch {
	case pct >= m.cfg.StopPushPct:
		return StateBlocked
	case prev == StateBlocked && pct >= m.cfg.HysteresisPct:
		// Still above hysteresis threshold; stay blocked.
		return StateBlocked
	case pct >= m.cfg.WarnPct:
		return StateWarned
	default:
		return StateNormal
	}
}

func (m *Monitor) applyTransition(prev, next State, pct float64) {
	m.log.Info("quota state transition",
		"op", "quota_transition",
		"from", string(prev),
		"to", string(next),
		"used_percent", pct,
		"dry_run", m.cfg.DryRun,
	)

	switch next {
	case StateWarned:
		m.emitEvent("quota.warning", pct)
		// If we were blocked and dropped to warned, resume pushes.
		if prev == StateBlocked {
			m.resumePush()
		}
	case StateBlocked:
		m.emitEvent("quota.exhausted", pct)
		m.pausePush()
	case StateNormal:
		// Warned state does not pause push, so only resume from blocked.
		if prev == StateBlocked {
			m.resumePush()
		}
	}
}

func (m *Monitor) pausePush() {
	if m.cfg.DryRun {
		m.log.Info("dry-run: would pause push workers",
			"op", "quota_pause_push",
		)
		return
	}
	if m.push != nil {
		m.push.PausePush()
	}
}

func (m *Monitor) resumePush() {
	if m.cfg.DryRun {
		m.log.Info("dry-run: would resume push workers",
			"op", "quota_resume_push",
		)
		return
	}
	if m.push != nil {
		m.push.ResumePush()
	}
}

func (m *Monitor) emitEvent(eventType string, pct float64) {
	if m.pub == nil {
		return
	}
	m.mu.RLock()
	used, total := m.lastQuota.Used, m.lastQuota.Total
	m.mu.RUnlock()
	topic := m.pub.Topic("events", eventType)
	payload := map[string]any{
		"ts":           m.now().UTC().Format(time.RFC3339),
		"type":         eventType,
		"used_percent": pct,
		"used_bytes":   used,
		"total_bytes":  total,
	}
	if err := m.pub.PublishJSON(topic, payload); err != nil {
		m.log.Error("failed to publish quota event",
			"error", err,
			"event_type", eventType,
		)
	}
}
