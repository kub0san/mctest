// Package ops is the daemon-wide operation vocabulary. The instance lifecycle
// owns persistence; this package gives the API and other services one stable
// name for the persisted shape.
package ops

import "mctest/internal/instance"

// Operation is one persisted mutating operation (alias of the lifecycle type).
type Operation = instance.Operation

// OpError is the operation's persisted error report.
type OpError = instance.OpError

// Operation states.
const (
	Queued    = instance.OpQueued
	Running   = instance.OpRunning
	Succeeded = instance.OpSucceeded
	Failed    = instance.OpFailed
)
