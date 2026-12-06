package control

import "sort"

// Schema and API versions of the mount document (design section 6.6.2).
const (
	SchemaVersion = "1.0"
	APIVersion    = "v1"
)

// State is the lifecycle state reported by GET /v1/mount.
type State string

// The three states of the mount document.
const (
	StateStarting State = "starting"
	StateMounted  State = "mounted"
	StateStopping State = "stopping"
)

// MountDoc is the GET /v1/mount document. Absent values are JSON null, never
// "" (status-v2.md section 5.3). Contributors may set the pointer fields.
type MountDoc struct {
	Schema     string     `json:"schema"`
	API        string     `json:"api"`
	Epoch      string     `json:"epoch"`
	Seq        uint64     `json:"seq"`
	TS         string     `json:"ts"`
	Version    string     `json:"version"`
	State      State      `json:"state"`
	MountPoint string     `json:"mount_point"`
	Features   []string   `json:"features"`
	Drive      DriveDoc   `json:"drive"`
	Quota      *QuotaDoc  `json:"quota"`
	Cache      CacheDoc   `json:"cache"`
	Uploads    UploadsDoc `json:"uploads"`
}

// DriveDoc is the Drive reachability block; every value is null until a later
// child (design D2, drive_reachable) computes it.
type DriveDoc struct {
	Reachable *bool   `json:"reachable"`
	LastOK    *string `json:"last_ok"`
	LastError *string `json:"last_error"`
}

// QuotaDoc is the Drive quota block, null until a cheap source exists.
type QuotaDoc struct {
	UsedBytes   int64  `json:"used_bytes"`
	TotalBytes  int64  `json:"total_bytes"`
	RefreshedAt string `json:"refreshed_at"`
}

// CacheDoc is the VFS cache block. The pin fields are null until the pin
// endpoints (#219) contribute them.
type CacheDoc struct {
	UsedBytes     int64  `json:"used_bytes"`
	CapBytes      int64  `json:"cap_bytes"`
	Files         int    `json:"files"`
	OutOfSpace    bool   `json:"out_of_space"`
	PinnedBytes   *int64 `json:"pinned_bytes"`
	PinLimitBytes *int64 `json:"pin_limit_bytes"`
}

// UploadsDoc counts the write-back queue.
type UploadsDoc struct {
	Queued     int `json:"queued"`
	InProgress int `json:"in_progress"`
	Retrying   int `json:"retrying"`
}

// CacheStats is what the VFS reports about its disk cache.
type CacheStats struct {
	UsedBytes         int64
	Files             int
	OutOfSpace        bool
	UploadsQueued     int
	UploadsInProgress int
}

// StatsSource reads the VFS cache statistics. ok is false while the VFS is
// not ready, which makes GET /v1/mount answer 503 "starting".
type StatsSource interface {
	CacheStats() (stats CacheStats, ok bool)
}

// MountContributor adds to the mount document. Later children (pins, change
// feed, per-path status) implement it; nothing here knows their logic.
type MountContributor interface {
	// Features returns the feature tokens this contributor provides.
	Features() []string
	// ContributeMount fills fields of doc (for example the cache pin
	// fields). It runs on every GET /v1/mount and must not block.
	ContributeMount(doc *MountDoc)
}

// SeqSource gives the change-feed position for the seq field.
type SeqSource interface {
	Seq() uint64
}

// mergeFeatures merges and sorts the tokens of every contributor; the result
// is never nil so the JSON is [] and not null.
func mergeFeatures(cs []MountContributor) []string {
	seen := make(map[string]struct{})
	out := []string{}
	for _, c := range cs {
		for _, f := range c.Features() {
			if _, dup := seen[f]; !dup {
				seen[f] = struct{}{}
				out = append(out, f)
			}
		}
	}
	sort.Strings(out)
	return out
}
