package instance

import (
	"context"
	"testing"
	"time"
)

// TestRunDetachedSurvivesRequestCancel (#159): a client timeout or disconnect
// cancels the request context, but the persisted operation keeps running and
// records its real outcome. Without the detached context the copy would die and
// the row would stay running forever.
func TestRunDetachedSurvivesRequestCancel(t *testing.T) {
	db, dir := newTestDB(t)
	l := testLifecycle(t, db, LifecycleConfig{})
	seedInstance(t, db, "inst-1", STOPPED, Temporary, "user", Immediate, dir)

	ctx, cancel := context.WithCancel(internalCtx())
	defer cancel()
	release := make(chan struct{})
	op, err := l.RunDetached(ctx, "inst-1", "baseline_capture", func(bg context.Context) error {
		<-release
		return bg.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	cancel() // the HTTP client went away
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		switch st := operationState(t, db, op.ID); st {
		case OpSucceeded:
			return
		case OpFailed:
			t.Fatalf("detached operation failed after the request was canceled")
		}
		if time.Now().After(deadline) {
			t.Fatalf("detached operation never finished")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
