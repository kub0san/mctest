package instance

import (
	"encoding/json"
	"path/filepath"
	"time"

	"mctest/internal/daemon/auth"
)

// Category is who owns an instance's lifetime: persistent rows are
// admin-managed and never auto-deleted; temporary rows follow a cleanup policy.
type Category string

const (
	Persistent Category = "persistent"
	Temporary  Category = "temporary"
)

// Policy is the cleanup policy applied when a temporary instance's session,
// TTL or idle window ends.
type Policy string

const (
	Immediate         Policy = "immediate"
	Timeout           Policy = "timeout"
	PreserveOnFailure Policy = "preserve-on-failure"
	PreserveManual    Policy = "preserve-manual"
)

// State is the persisted lifecycle state (§10.2).
type State string

const (
	CREATED        State = "CREATED"
	PROVISIONING   State = "PROVISIONING"
	STARTING       State = "STARTING"
	READY          State = "READY"
	STOPPING       State = "STOPPING"
	STOPPED        State = "STOPPED"
	CLEANUP        State = "CLEANUP"
	CLEANUP_FAILED State = "CLEANUP_FAILED"
	FAILED         State = "FAILED"
	DELETED        State = "DELETED"
)

// Event drives one state transition.
type Event string

const (
	EvProvision          Event = "provision"
	EvProvisioned        Event = "provisioned"
	EvProvisionedStopped Event = "provisioned_stopped"
	EvReadinessOK        Event = "readiness_ok"
	EvExit               Event = "exit"
	EvTimeout            Event = "timeout"
	EvStart              Event = "start"
	EvStopReq            Event = "stop_requested"
	EvDestroy            Event = "destroy_requested"
	EvCleanup            Event = "cleanup"
	EvExited             Event = "exited"
	EvDestroyIntent      Event = "destroy_intent"
	EvCleanupDone        Event = "cleanup_done"
	EvCleanupErr         Event = "cleanup_error"
	EvRetryCleanup       Event = "retry_cleanup"
	EvCrash              Event = "crash"
	EvRetryStart         Event = "retry_start"
)

// transitions is the single transition table. READY has no direct CLEANUP
// edge: a destroy from a running instance must stop it first, which is what
// makes the durable destroy intent (EvDestroy then EvDestroyIntent) safe.
var transitions = map[State]map[Event]State{
	CREATED: {
		EvProvision: PROVISIONING,
		EvDestroy:   CLEANUP,
		EvCrash:     FAILED,
	},
	PROVISIONING: {
		EvProvisioned:        STARTING,
		EvProvisionedStopped: STOPPED,
		EvExit:               FAILED,
		EvTimeout:            FAILED,
		EvCrash:              FAILED,
		EvDestroy:            CLEANUP,
	},
	STARTING: {
		EvReadinessOK: READY,
		EvExit:        FAILED,
		EvTimeout:     FAILED,
		EvCrash:       FAILED,
		EvStopReq:     STOPPING,
		EvDestroy:     STOPPING, // process already launched: stop it first
	},
	READY: {
		EvStopReq: STOPPING,
		EvDestroy: STOPPING, // durable intent: stop first, never CLEANUP directly
		EvCrash:   FAILED,
	},
	STOPPING: {
		EvExited: STOPPED,
		EvCrash:  FAILED,
	},
	STOPPED: {
		EvStart:         STARTING,
		EvDestroy:       CLEANUP,
		EvDestroyIntent: CLEANUP, // intent applied after the process exited
	},
	FAILED: {
		EvRetryStart:    STARTING,
		EvDestroy:       CLEANUP,
		EvDestroyIntent: CLEANUP,
	},
	CLEANUP: {
		EvCleanupDone: DELETED,
		EvCleanupErr:  CLEANUP_FAILED,
	},
	CLEANUP_FAILED: {
		EvRetryCleanup: CLEANUP,
		EvDestroy:      CLEANUP,
	},
	DELETED: {},
}

// Next applies one event to a state. Unknown transitions are INVALID_STATE:
// callers never guess, they are told.
func Next(from State, ev Event) (State, error) {
	if to, ok := transitions[from][ev]; ok {
		return to, nil
	}
	return from, auth.Coded("INVALID_STATE", "no transition from %s on %s", from, ev)
}

// Instance is the persisted instance row plus its reserved slot.
type Instance struct {
	ID                  string
	State               State
	Category            Category
	Owner               string
	CleanupPolicy       Policy
	TTLHours            int
	ExpiresAt           time.Time
	LastActivity        time.Time
	Dir                 string
	HeapMB              int
	Slot                Slot
	CredentialID        string
	SessionID           string
	TerminalIntent      string
	ProtectedPersistent bool
}

// WorkingDir is the instance's Minecraft server root. Before provisioning
// records Dir it falls back to the canonical data-root layout.
func (i Instance) WorkingDir(dataRoot string) string {
	root := i.Dir
	if root == "" && dataRoot != "" {
		root = filepath.Join(dataRoot, "instances", i.ID)
	}
	return filepath.Join(root, "server")
}

// ServerDir is the Minecraft server root under the recorded instance
// directory. Unlike WorkingDir it has no data-root fallback: callers that may
// hold an unprovisioned row use WorkingDir.
func (i Instance) ServerDir() string { return filepath.Join(i.Dir, "server") }

// CreateRequest is the create call's input. Owner, CredentialID, SessionID and
// Migration are set by the service, never trusted from an agent's body.
type CreateRequest struct {
	Software        string
	Version         string
	Build           string
	Channel         string
	HeapMB          int
	Autostart       bool
	Category        Category
	CleanupPolicy   Policy
	TTLHours        int
	PluginSets      []string
	ExplicitPlugins []string
	ExcludePlugins  []string
	WorldSource     WorldSource
	CustomJarPath   string
	// Ops and Whitelist* override the daemon's provisioning profile for one
	// instance (nil/omitted keeps the daemon defaults).
	Ops              []string
	Whitelist        *bool
	WhitelistPlayers []string
	Owner            string
	CredentialID     string
	SessionID        string
	Migration        bool
	// SlotHolder is the instance id whose reserved pool slot this create
	// adopts instead of allocating a new one. It is only honoured for a
	// migration create by the internal principal (#37).
	SlotHolder string
}

// UnmarshalJSON defaults Autostart to true when the field is omitted, per
// design 10.7 "create autostarts by default". An explicit false is preserved.
func (r *CreateRequest) UnmarshalJSON(data []byte) error {
	type alias CreateRequest
	var aux alias
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*r = CreateRequest(aux)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	rawValue, ok := raw["autostart"]
	if !ok {
		rawValue, ok = raw["Autostart"]
	}
	if !ok {
		r.Autostart = true // design 10.7: create autostarts by default
		return nil
	}
	return json.Unmarshal(rawValue, &r.Autostart)
}

// WorldSource names where an instance's world comes from (empty = fresh).
type WorldSource struct {
	Kind string
	Path string
}

// Operation is one persisted mutating operation.
type Operation struct {
	ID             string
	Kind           string
	InstanceID     string
	State          string
	Progress       int
	Error          *OpError
	TerminalIntent string
}

// OpError is the operation's persisted error report.
type OpError struct {
	Code        string
	Message     string
	Retryable   bool
	Diagnostics string
}

// Operation states.
const (
	OpQueued    = "queued"
	OpRunning   = "running"
	OpSucceeded = "succeeded"
	OpFailed    = "failed"
)

// Terminal reports whether an operation state is final.
func (o Operation) Terminal() bool { return o.State == OpSucceeded || o.State == OpFailed }
