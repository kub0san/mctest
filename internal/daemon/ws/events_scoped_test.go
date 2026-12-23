package ws

import (
	"path/filepath"
	"testing"
	"time"

	"mctest/internal/store"
)

func TestEventsStreamOwnerScoped(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := NewEventBus(st.DB())
	b.Clock = func() time.Time { return time.Now().UTC() }

	subAll := b.Subscribe("")
	defer b.Unsubscribe(subAll)
	subAgent := b.Subscribe("agent:a:s1")
	defer b.Unsubscribe(subAgent)

	if _, err := b.Publish(Event{Type: "activity", Owner: "agent:a:s1", Action: "mine"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Publish(Event{Type: "activity", Owner: "agent:b:s2", Action: "theirs"}); err != nil {
		t.Fatal(err)
	}

	drain := func(sub *Subscription, want int) []Event {
		var got []Event
		deadline := time.Now().Add(2 * time.Second)
		for len(got) < want && time.Now().Before(deadline) {
			select {
			case ev := <-sub.C:
				got = append(got, ev)
			default:
				time.Sleep(5 * time.Millisecond)
			}
		}
		return got
	}

	if got := drain(subAll, 2); len(got) != 2 {
		t.Fatalf("all-owner stream got %d events, want 2", len(got))
	}
	if got := drain(subAgent, 1); len(got) != 1 || got[0].Owner != "agent:a:s1" {
		t.Fatalf("agent stream got %+v, want only its own event", got)
	}

	own, _, err := b.Replay(0, "agent:a:s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(own) != 1 || own[0].Owner != "agent:a:s1" {
		t.Fatalf("agent replay = %+v, want only its own event", own)
	}
	all, _, err := b.Replay(0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("admin replay = %d events, want 2", len(all))
	}
}

// TestDrainDuringReplayPreventsResync: while replay is written out, live
// events must be drained into a local slice. With a tiny buffer, not draining
// would drop the subscription (ErrResyncRequired) on the second round.
func TestDrainDuringReplayPreventsResync(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := NewEventBus(st.DB())
	b.Buffer = 2
	sub := b.Subscribe("")
	defer b.Unsubscribe(sub)

	var pending []Event
	for round := 0; round < 3; round++ {
		// Two live events arrive while one replayed event is written.
		for i := 0; i < 2; i++ {
			if _, err := b.Publish(Event{Type: "state"}); err != nil {
				t.Fatal(err)
			}
		}
		var open bool
		pending, open = drainAvailable(sub, pending)
		if !open {
			t.Fatalf("round %d: subscription closed", round)
		}
		if err := sub.Err(); err != nil {
			t.Fatalf("round %d: subscription dropped during replay: %v", round, err)
		}
	}
	if len(pending) != 6 {
		t.Fatalf("drained %d events, want 6", len(pending))
	}
}
