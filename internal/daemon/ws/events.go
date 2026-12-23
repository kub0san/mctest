package ws

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"mctest/internal/daemon/auth"
)

// ErrResyncRequired is reported to a consumer that fell behind the bounded
// buffer: it must drop its cursor and fetch full state. The WS layer maps it
// to a close with reason "resync_required".
var ErrResyncRequired = errors.New("resync_required")

// Event is one row of the daemon's event/activity feed. Seq is the durable,
// monotonic cursor; clients replay from it after a reconnect.
type Event struct {
	Seq        int64  `json:"seq"`
	Time       string `json:"time,omitempty"`
	Type       string `json:"type"`
	InstanceID string `json:"instance_id,omitempty"`
	Owner      string `json:"owner,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	Action     string `json:"action,omitempty"`
	Result     string `json:"result,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

const (
	defaultRetention = 1000
	defaultBuffer    = 64
)

// EventBus persists events with a bounded retention window and fans them out
// to live subscribers through bounded per-client buffers. A subscriber that
// cannot keep up is disconnected (ErrResyncRequired) instead of growing the
// daemon's memory.
type EventBus struct {
	DB        *sql.DB
	Retention int // events kept in SQLite; 0 = 1000
	Buffer    int // per-subscriber buffer; 0 = 64
	Clock     Clock

	mu   sync.Mutex
	subs map[*Subscription]struct{}
}

// NewEventBus builds a bus over the store.
func NewEventBus(db *sql.DB) *EventBus {
	return &EventBus{DB: db, subs: map[*Subscription]struct{}{}}
}

func (b *EventBus) retention() int {
	if b.Retention > 0 {
		return b.Retention
	}
	return defaultRetention
}

func (b *EventBus) buffer() int {
	if b.Buffer > 0 {
		return b.Buffer
	}
	return defaultBuffer
}

// Publish appends one event, trims the retention window and fans out to live
// subscribers without ever blocking on a slow one.
func (b *EventBus) Publish(ev Event) (int64, error) {
	if ev.Time == "" {
		ev.Time = b.Clock.now().UTC().Format(time.RFC3339Nano)
	}
	res, err := b.DB.Exec(`INSERT INTO events(ts, kind, instance_id, owner, session_id, action, result, detail)
		VALUES (?,?,?,?,?,?,?,?)`, ev.Time, ev.Type, ev.InstanceID, ev.Owner, ev.SessionID, ev.Action, ev.Result, ev.Detail)
	if err != nil {
		return 0, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	ev.Seq = seq
	if _, err := b.DB.Exec(`DELETE FROM events WHERE seq <= ?`, seq-int64(b.retention())); err != nil {
		return seq, err
	}

	b.mu.Lock()
	var dead []*Subscription
	for sub := range b.subs {
		if sub.ownerPrefix != "" && !strings.HasPrefix(ev.Owner, sub.ownerPrefix) {
			continue // this subscriber never sees other owners' events
		}
		if !sub.deliver(ev) {
			dead = append(dead, sub)
		}
	}
	for _, sub := range dead {
		delete(b.subs, sub)
	}
	b.mu.Unlock()
	return seq, nil
}

// Replay returns events after cursor scoped to one owner prefix ("" = all).
// resync=true means the cursor fell out of the retention window (or is
// invalid) and the client must fetch full state.
func (b *EventBus) Replay(cursor int64, ownerPrefix string) (events []Event, resync bool, err error) {
	var minSeq, maxSeq sql.NullInt64
	if err := b.DB.QueryRow(`SELECT MIN(seq), MAX(seq) FROM events`).Scan(&minSeq, &maxSeq); err != nil {
		return nil, false, err
	}
	if cursor < 0 {
		return nil, true, nil
	}
	if !minSeq.Valid {
		return nil, false, nil // nothing published yet: no gap to resync
	}
	if cursor > maxSeq.Int64 || cursor < minSeq.Int64-1 {
		return nil, true, nil
	}
	events, err = b.read(cursor, 0, ownerPrefix)
	return events, false, err
}

// Page reads the activity feed after cursor, oldest first, optionally limited
// to one owner prefix (an agent sees only its own rows).
func (b *EventBus) Page(cursor int64, limit int, ownerPrefix string) ([]Event, error) {
	return b.read(cursor, limit, ownerPrefix)
}

func (b *EventBus) read(cursor int64, limit int, ownerPrefix string) ([]Event, error) {
	q := `SELECT seq, ts, kind, instance_id, owner, session_id, action, result, detail
		FROM events WHERE seq > ?`
	args := []any{cursor}
	if ownerPrefix != "" {
		// Literal prefix, never LIKE: agent names may contain % or _, which
		// must not widen the filter onto other agents' rows.
		q += ` AND substr(owner, 1, length(?)) = ?`
		args = append(args, ownerPrefix, ownerPrefix)
	}
	q += ` ORDER BY seq`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := b.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var ev Event
		if err := rows.Scan(&ev.Seq, &ev.Time, &ev.Type, &ev.InstanceID, &ev.Owner,
			&ev.SessionID, &ev.Action, &ev.Result, &ev.Detail); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// Subscribe registers a live consumer scoped to one owner prefix ("" = all).
func (b *EventBus) Subscribe(ownerPrefix string) *Subscription {
	sub := &Subscription{ch: make(chan Event, b.buffer()), bus: b, ownerPrefix: ownerPrefix}
	sub.C = sub.ch
	b.mu.Lock()
	b.subs[sub] = struct{}{}
	b.mu.Unlock()
	return sub
}

// Unsubscribe removes a consumer. Safe to call after the subscription failed.
func (b *EventBus) Unsubscribe(sub *Subscription) {
	b.mu.Lock()
	delete(b.subs, sub)
	b.mu.Unlock()
	sub.mu.Lock()
	if !sub.closed {
		sub.closed = true
		close(sub.ch)
	}
	sub.mu.Unlock()
}

// Subscription is one bounded live consumer.
type Subscription struct {
	C <-chan Event

	ch          chan Event
	bus         *EventBus
	ownerPrefix string // "" = every owner; otherwise literal owner prefix
	mu          sync.Mutex
	err         error
	closed      bool
}

// Err reports why the subscription ended: nil for a normal close,
// ErrResyncRequired when the client fell behind.
func (s *Subscription) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// deliver is called with the bus lock held; it never blocks.
func (s *Subscription) deliver(ev Event) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.ch <- ev:
		return true
	default:
		s.err = ErrResyncRequired
		s.closed = true
		close(s.ch)
		return false
	}
}

// drainAvailable moves every buffered live event from sub into pending
// without blocking, and reports whether the subscription is still open.
// Draining during replay keeps the bounded buffer from filling and dropping
// the subscription while replay is written out.
func drainAvailable(sub *Subscription, pending []Event) ([]Event, bool) {
	for {
		select {
		case ev, open := <-sub.C:
			if !open {
				return pending, false
			}
			pending = append(pending, ev)
		default:
			return pending, true
		}
	}
}

// CloseReason is the WS close reason for a subscription error.
func CloseReason(err error) string {
	if errors.Is(err, ErrResyncRequired) {
		return "resync_required"
	}
	return ""
}

// ParseCursor parses a ?cursor= query value; an empty value is 0. ok=false
// means invalid: the stream answers with one resync frame.
func ParseCursor(raw string) (int64, bool) {
	if raw == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// EventsHandler serves WS /events: ticket auth, optional cursor replay, then
// live frames. One resync frame (not a backlog) answers a stale cursor.
// ownerFilter scopes the events stream to one principal: admins and internal
// operations see everything; an agent sees only its own session's owner rows.
func ownerFilter(p auth.Principal) string {
	if p.Internal || p.Class != "agent" {
		return ""
	}
	if p.SessionID == "" {
		return "agent:" + p.CredentialID + ":no-session" // never matches: deny
	}
	return "agent:" + p.CredentialID + ":" + p.SessionID
}

type EventsHandler struct {
	Bus     *EventBus
	Tickets *TicketIssuer
}

// Serve upgrades, authenticates and streams.
func (h *EventsHandler) Serve(w http.ResponseWriter, r *http.Request) {
	conn, err := AcceptTicket(w, r, h.Tickets, "events")
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := conn.Ctx

	// Subscribe before replay so no event falls between the two. The stream
	// is owner-scoped: an agent sees only its own session's events.
	prefix := ownerFilter(conn.Principal)
	sub := h.Bus.Subscribe(prefix)
	defer h.Bus.Unsubscribe(sub)

	last := int64(0)
	send := func(ev Event) bool {
		if ev.Seq <= last {
			return true
		}
		if err := WriteJSON(ctx, conn.Conn, ev); err != nil {
			return false
		}
		last = ev.Seq
		return true
	}

	// pending holds live events drained while replay is written out, so the
	// bounded subscription buffer cannot overflow (and drop the subscription)
	// because of a long replay. subOpen tracks whether sub.C is still open.
	var pending []Event
	subOpen := true

	if raw := r.URL.Query().Get("cursor"); raw != "" {
		cursor, ok := ParseCursor(raw)
		if !ok {
			if WriteJSON(ctx, conn.Conn, map[string]string{"type": "resync"}) != nil {
				return
			}
		} else {
			events, resync, err := h.Bus.Replay(cursor, prefix)
			if err != nil {
				return
			}
			if resync {
				if WriteJSON(ctx, conn.Conn, map[string]string{"type": "resync"}) != nil {
					return
				}
			} else {
				pending, subOpen = drainAvailable(sub, pending)
				for _, ev := range events {
					if !send(ev) {
						return
					}
					if subOpen {
						pending, subOpen = drainAvailable(sub, pending)
					}
				}
			}
		}
	}

	if WriteJSON(ctx, conn.Conn, map[string]string{"type": "ready"}) != nil {
		return
	}
	// Flush what arrived during replay, still draining between writes for the
	// same reason. A closed subscription is reported by the live loop below.
	for len(pending) > 0 {
		if !send(pending[0]) {
			return
		}
		pending = pending[1:]
		if subOpen {
			pending, subOpen = drainAvailable(sub, pending)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev, open := <-sub.C:
			if !open {
				if reason := CloseReason(sub.Err()); reason != "" {
					conn.Close(websocket.StatusPolicyViolation, reason)
				} else {
					conn.Close(websocket.StatusNormalClosure, "")
				}
				return
			}
			if !send(ev) {
				return
			}
		}
	}
}
