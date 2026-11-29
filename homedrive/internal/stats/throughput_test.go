package stats

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/syncer"
)

func up(tr *Tracker, at time.Time, bytes int64) {
	tr.Record(syncer.Outcome{Op: syncer.OutPush, Dir: syncer.DirUp, Bytes: bytes, At: at})
}

// clock is a settable clock.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func TestThroughput_FreshStartCovered(t *testing.T) {
	tests := []struct {
		name        string
		elapsed     time.Duration
		wantCovered map[string]int64
	}{
		{"10s_after_start", 10 * time.Second,
			map[string]int64{"1m": 10, "5m": 10, "1h": 10, "24h": 10, "7d": 10}},
		{"90s_after_start", 90 * time.Second,
			map[string]int64{"1m": 60, "5m": 90, "1h": 90, "24h": 90, "7d": 90}},
		{"2h_after_start", 2 * time.Hour,
			map[string]int64{"1m": 60, "5m": 300, "1h": 3600, "24h": 7200, "7d": 7200}},
		{"8d_after_start", 8 * 24 * time.Hour,
			map[string]int64{"1m": 60, "5m": 300, "1h": 3600, "24h": 86400, "7d": 604800}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &clock{t0}
			tr := New(Config{Now: c.now})
			c.t = t0.Add(tc.elapsed)
			up(tr, c.t, 1000)
			tp := tr.Snapshot(c.t).Throughput
			for w, want := range tc.wantCovered {
				if tp[w].CoveredS != want {
					t.Errorf("%s covered_s = %d, want %d", w, tp[w].CoveredS, want)
				}
			}
			if tp["1m"].WindowS != 60 || tp["7d"].WindowS != 7*24*3600 {
				t.Errorf("window_s = %d / %d", tp["1m"].WindowS, tp["7d"].WindowS)
			}
			// 1000 B in the current slot / covered seconds of the 1m window.
			want := 1000 / float64(tc.wantCovered["1m"])
			if r := tp["1m"].RateUpBps; r == nil || *r != want {
				t.Errorf("1m rate_up = %v, want %v", r, want)
			}
			if tp["1m"].RateDownBps != nil {
				t.Errorf("rate_down with no download = %v, want nil", *tp["1m"].RateDownBps)
			}
		})
	}
}

func TestThroughput_EmptyWindowRateNull(t *testing.T) {
	c := &clock{t0}
	tr := New(Config{Now: c.now})
	c.t = t0.Add(time.Hour)
	tp := tr.Snapshot(c.t).Throughput
	if len(tp) != 5 {
		t.Fatalf("windows = %d, want 5", len(tp))
	}
	for w, v := range tp {
		if v.RateUpBps != nil || v.RateDownBps != nil {
			t.Errorf("%s: empty window has a rate", w)
		}
	}
	// A zero-byte file is data: rate 0, not null.
	up(tr, c.t, 0)
	tp = tr.Snapshot(c.t).Throughput
	if r := tp["1m"].RateUpBps; r == nil || *r != 0 {
		t.Errorf("zero-byte file rate = %v, want 0", r)
	}
	if tp["1m"].FilesUp != 1 {
		t.Errorf("files_up = %d", tp["1m"].FilesUp)
	}
}

func TestThroughput_FineRingEdges(t *testing.T) {
	// base is slot aligned + 3s, so the current slot is partial.
	base := time.Date(2026, 11, 15, 12, 0, 3, 0, time.UTC)
	tests := []struct {
		name   string
		age    time.Duration // record age at snapshot time
		want1m int64
		want5m int64
	}{
		{"current_slot", 0, 1, 1},
		{"last_slot_of_1m", 53 * time.Second, 1, 1},
		{"first_slot_out_of_1m", 54 * time.Second, 0, 1},
		{"last_slot_of_5m", 293 * time.Second, 0, 1},
		{"first_slot_out_of_5m", 294 * time.Second, 0, 0},
		{"older_than_ring", time.Hour, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &clock{base.Add(-2 * time.Hour)}
			tr := New(Config{Now: c.now})
			c.t = base
			up(tr, base.Add(-tc.age), 100)
			tp := tr.Snapshot(base).Throughput
			if tp["1m"].FilesUp != tc.want1m || tp["5m"].FilesUp != tc.want5m {
				t.Errorf("1m/5m files = %d/%d, want %d/%d",
					tp["1m"].FilesUp, tp["5m"].FilesUp, tc.want1m, tc.want5m)
			}
		})
	}
}

func TestThroughput_FineRingRollover(t *testing.T) {
	base := time.Date(2026, 11, 15, 12, 0, 3, 0, time.UTC)
	c := &clock{base}
	tr := New(Config{Now: c.now})
	up(tr, c.t, 100)
	// One full ring turn later the same slot position is reused: the old
	// content must be cleared, not added to.
	c.t = base.Add(fineSlots * FineSlotSize)
	up(tr, c.t, 7)
	tp := tr.Snapshot(c.t).Throughput
	if tp["5m"].BytesUp != 7 || tp["5m"].FilesUp != 1 {
		t.Errorf("5m = %d B / %d files, want 7 / 1 (no double count)", tp["5m"].BytesUp, tp["5m"].FilesUp)
	}
}

func TestThroughput_ClockSkew(t *testing.T) {
	c := &clock{t0}
	tr := New(Config{Now: c.now})
	// A record dated in the future is clamped to now: counted once, now.
	up(tr, t0.Add(10*time.Minute), 50)
	tp := tr.Snapshot(t0).Throughput
	if tp["1m"].BytesUp != 50 || tp["5m"].FilesUp != 1 {
		t.Errorf("future record: 1m = %d B, 5m files = %d, want 50 / 1", tp["1m"].BytesUp, tp["5m"].FilesUp)
	}
	// The clock steps back 20 min: the stale slot is ahead of now and
	// ignored; a new record at the earlier time is counted alone.
	c.t = t0.Add(-20 * time.Minute)
	up(tr, c.t, 5)
	tp = tr.Snapshot(c.t).Throughput
	if tp["5m"].BytesUp != 5 {
		t.Errorf("after clock step back 5m = %d B, want 5", tp["5m"].BytesUp)
	}
	if tp["1m"].CoveredS != 0 {
		t.Errorf("covered_s with since in the future = %d, want 0", tp["1m"].CoveredS)
	}
	if tp["1m"].RateUpBps != nil {
		t.Errorf("rate with covered_s 0 must be null")
	}
}

func TestThroughput_RestartKeepsCoverage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.db")
	c := &clock{t0}

	j := newJournal(t, path)
	tr := New(Config{Store: j, Now: c.now})
	if err := tr.Load(); err != nil {
		t.Fatal(err)
	}
	tr.RecordStart()
	c.t = t0.Add(3 * time.Hour)
	up(tr, c.t, 3600)
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	_ = j.Close()

	// Restart 1h later: 4h since the first run, not since this process.
	c.t = t0.Add(4 * time.Hour)
	j = newJournal(t, path)
	defer func() { _ = j.Close() }()
	tr = New(Config{Store: j, Now: c.now})
	if err := tr.Load(); err != nil {
		t.Fatal(err)
	}
	tp := tr.Snapshot(c.t).Throughput
	if tp["24h"].CoveredS != 4*3600 || tp["7d"].CoveredS != 4*3600 || tp["1h"].CoveredS != 3600 {
		t.Errorf("covered 1h/24h/7d = %d/%d/%d", tp["1h"].CoveredS, tp["24h"].CoveredS, tp["7d"].CoveredS)
	}
	if tp["24h"].BytesUp != 3600 {
		t.Errorf("24h bytes_up after restart = %d, want 3600", tp["24h"].BytesUp)
	}
	if r := tp["24h"].RateUpBps; r == nil || *r != 3600.0/(4*3600) {
		t.Errorf("24h rate_up = %v, want %v", r, 3600.0/(4*3600))
	}
	// The fine ring is memory only: gone after restart, rate null.
	if tp["5m"].FilesUp != 0 || tp["5m"].RateUpBps != nil {
		t.Errorf("5m after restart = %+v, want empty", tp["5m"])
	}
}

func TestThroughput_FineCoverageRestartsWithProcess(t *testing.T) {
	tests := []struct {
		name        string
		sinceAge    time.Duration // age of the persisted stats.since at restart
		afterStart  time.Duration // snapshot time after the restart
		wantCovered map[string]int64
	}{
		{"old_store_5s_after_restart", 48 * time.Hour, 5 * time.Second,
			map[string]int64{"1m": 5, "5m": 5, "1h": 3600, "24h": 86400, "7d": 172805}},
		{"old_store_90s_after_restart", 48 * time.Hour, 90 * time.Second,
			map[string]int64{"1m": 60, "5m": 90, "1h": 3600, "24h": 86400, "7d": 172890}},
		{"young_store_1h_up_bound_by_since", 3 * time.Second, 5 * time.Second,
			map[string]int64{"1m": 5, "5m": 5, "1h": 8, "24h": 8, "7d": 8}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "j.db")
			c := &clock{t0}
			j := newJournal(t, path)
			defer func() { _ = j.Close() }()
			since := t0.Add(-tc.sinceAge)
			meta := map[string]string{metaSince: since.Format(time.RFC3339Nano)}
			if err := j.SaveStats(nil, "", meta); err != nil {
				t.Fatal(err)
			}
			tr := New(Config{Store: j, Now: c.now}) // process start = t0
			if err := tr.Load(); err != nil {
				t.Fatal(err)
			}
			c.t = t0.Add(tc.afterStart)
			up(tr, c.t, 500)
			tp := tr.Snapshot(c.t).Throughput
			for w, want := range tc.wantCovered {
				if tp[w].CoveredS != want {
					t.Errorf("%s covered_s = %d, want %d", w, tp[w].CoveredS, want)
				}
			}
			if r := tp["1m"].RateUpBps; r == nil || *r != 500/float64(tc.wantCovered["1m"]) {
				t.Errorf("1m rate_up = %v, want %v", r, 500/float64(tc.wantCovered["1m"]))
			}
		})
	}
}

func TestThroughput_LegacyStoreUsesOldestBucket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.db")
	c := &clock{t0}
	j := newJournal(t, path)
	defer func() { _ = j.Close() }()
	// A bucket but no since meta row: a store from before schema 2.2.
	old := bucketStart(t0.Add(-5 * time.Hour))
	if err := j.SaveStats(map[string][]byte{bucketKey(old): []byte(`{"fu":1,"bu":10}`)}, "", nil); err != nil {
		t.Fatal(err)
	}
	tr := New(Config{Store: j, Now: c.now})
	if err := tr.Load(); err != nil {
		t.Fatal(err)
	}
	tp := tr.Snapshot(t0).Throughput
	if want := int64(t0.Sub(old) / time.Second); tp["24h"].CoveredS != want {
		t.Errorf("legacy covered_s = %d, want %d", tp["24h"].CoveredS, want)
	}
}

func TestThroughput_NilTracker(t *testing.T) {
	var tr *Tracker
	tp := tr.Snapshot(t0).Throughput
	if len(tp) != 5 || tp["1m"].CoveredS != 0 {
		t.Errorf("nil tracker throughput = %+v", tp)
	}
}
