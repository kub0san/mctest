// Package baseline captures immutable, sanitized world snapshots and
// environment baselines of a stopped server, and keeps their manifests.
package baseline

import (
	"time"
)

// Baseline states (§14). A capture is staged and verified before any row
// exists, so rows are born READY; only READY baselines are restorable.
const (
	BaselineCreating = "CREATING"
	BaselineReady    = "READY"
	BaselineDeleting = "DELETING"
)

// Kinds of baseline.
const (
	KindSnapshot = "snapshot"
	KindBaseline = "baseline"
)

// BaselineID identifies one captured baseline.
type BaselineID = string

// FileRecord is one file's identity inside a baseline: path relative to the
// server root, size and sha256.
type FileRecord struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Identity is a player identity: a name and (once resolved) its UUID.
type Identity struct {
	Name string `json:"name"`
	UUID string `json:"uuid,omitempty"`
}

// WorldRef points at the world part of a snapshot: its size and a digest over
// the included world files.
type WorldRef struct {
	SnapshotID string `json:"snapshot_id"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
}

// Manifest is the environment-baseline manifest (§14). Fields that need
// services this phase does not own (software/java resolution, startup args)
// stay empty until their producer exists; the snapshot metadata is complete.
type Manifest struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	CreatedAt  time.Time `json:"created_at"`
	Owner      string    `json:"owner"`
	InstanceID string    `json:"instance_id,omitempty"`
	// Name is the caller-supplied display name, if any.
	Name string `json:"name,omitempty"`

	// Files is every copied file, after sanitization, relative to the server
	// root. Jars are not copied (see Jars).
	Files []FileRecord `json:"files"`
	// Jars are recorded by name + sha256 instead of copied: re-fetchable from
	// the cache or catalog.
	Jars []FileRecord `json:"jars"`
	// ConfigSnapshot is the server.properties/config/ops.json subset of Files.
	ConfigSnapshot []FileRecord `json:"config_snapshot"`

	WorldDirs      []string  `json:"world_dirs"`
	PluginDataDirs []string  `json:"plugin_data_dirs"`
	WorldRef       *WorldRef `json:"world_ref,omitempty"`

	Sanitized             bool       `json:"sanitized"`
	PartiallySanitized    bool       `json:"partially_sanitized"`
	AllowedIdentities     []Identity `json:"allowed_identities"`
	SanitizedCategories   []string   `json:"sanitized_categories"`
	UnsanitizedCategories []string   `json:"unsanitized_categories"`

	// StartupArgs is the JVM + server command line, when known.
	StartupArgs []string `json:"startup_args"`
}

// Baseline is one immutable captured baseline as stored in SQLite and on disk.
type Baseline struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	State      string    `json:"state"`
	InstanceID string    `json:"instance_id,omitempty"`
	Owner      string    `json:"owner"`
	Dir        string    `json:"dir"`
	Manifest   Manifest  `json:"manifest"`
	CreatedAt  time.Time `json:"created_at"`
}
