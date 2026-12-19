// Package ws owns the daemon's WebSocket transport: one-time tickets (so
// credentials never appear in a URL), the event bus with replay/resync, and
// the console stream.
package ws

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"mctest/internal/daemon/auth"
)

// MaxFrameBytes caps every inbound WS frame (512 KiB). Reads past it close the
// connection: a client can never make the daemon buffer an unbounded frame.
const MaxFrameBytes = 512 * 1024

// authFrameTimeout is how long a client has to present its first auth frame.
const authFrameTimeout = 5 * time.Second

// Clock is the time seam; nil means time.Now.
type Clock func() time.Time

func (c Clock) now() time.Time {
	if c == nil {
		return time.Now()
	}
	return c()
}

// DefaultTicketTTL is the ticket lifetime: 60 s, one use.
const DefaultTicketTTL = 60 * time.Second

// Ticket is one short-lived WS credential. It is returned to the caller over
// authenticated HTTP and presented in the first WS frame, never in the URL.
type Ticket struct {
	Value     string    `json:"ticket"`
	Scope     string    `json:"scope"`
	ExpiresAt time.Time `json:"expires_at"`
}

type ticketEntry struct {
	principal auth.Principal
	scope     string
	expires   time.Time
}

// TicketIssuer mints and redeems single-use, expiring, scope-bound tickets.
// The store is in-memory on purpose: a ticket only bridges one HTTP request
// to one WS upgrade on the same daemon process.
type TicketIssuer struct {
	Clock Clock
	TTL   time.Duration

	// Check revalidates the principal at redeem time: revoked credentials and
	// closed sessions cannot redeem (nil = no check).
	Check func(auth.Principal) error

	mu      sync.Mutex
	byValue map[string]ticketEntry
}

// NewTicketIssuer builds an issuer with the 60 s TTL and the real clock.
func NewTicketIssuer() *TicketIssuer {
	return &TicketIssuer{byValue: map[string]ticketEntry{}}
}

// WithCheck installs the redeem-time revalidation hook.
func (t *TicketIssuer) WithCheck(check func(auth.Principal) error) *TicketIssuer {
	t.Check = check
	return t
}

func randomTicket() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Issue mints a ticket for p, valid only for scope. The scope itself is
// authorized by the caller (the HTTP handler) before Issue is reached.
func (t *TicketIssuer) Issue(p auth.Principal, scope string) (Ticket, error) {
	if scope == "" {
		return Ticket{}, auth.Coded("INVALID_REQUEST", "scope is required")
	}
	value, err := randomTicket()
	if err != nil {
		return Ticket{}, err
	}
	ttl := t.TTL
	if ttl <= 0 {
		ttl = DefaultTicketTTL
	}
	now := t.Clock.now()
	exp := now.Add(ttl)
	t.mu.Lock()
	t.sweepLocked(now)
	t.byValue[value] = ticketEntry{principal: p, scope: scope, expires: exp}
	t.mu.Unlock()
	return Ticket{Value: value, Scope: scope, ExpiresAt: exp}, nil
}

// Redeem consumes a ticket: it is deleted whether or not it is valid, so a
// rejected ticket can never be retried. Expiry and scope must match exactly,
// and the credential must still exist (revoked credentials cannot redeem).
func (t *TicketIssuer) Redeem(value, scope string) (auth.Principal, error) {
	t.mu.Lock()
	entry, ok := t.byValue[value]
	delete(t.byValue, value)
	t.mu.Unlock()
	if !ok {
		return auth.Principal{}, auth.Coded("UNAUTHORIZED", "unknown or already used ticket")
	}
	if !t.Clock.now().Before(entry.expires) {
		return auth.Principal{}, auth.Coded("UNAUTHORIZED", "ticket expired")
	}
	if entry.scope != scope {
		return auth.Principal{}, auth.Coded("FORBIDDEN_SCOPE", "ticket scope %q does not match %q", entry.scope, scope)
	}
	if t.Check != nil {
		if err := t.Check(entry.principal); err != nil {
			return auth.Principal{}, err
		}
	}
	return entry.principal, nil
}

func (t *TicketIssuer) sweepLocked(now time.Time) {
	for v, e := range t.byValue {
		if !now.Before(e.expires) {
			delete(t.byValue, v)
		}
	}
}

// Conn is an accepted, ticket-authenticated WS connection. Ctx is canceled
// when the peer goes away; writes should use it.
type Conn struct {
	*websocket.Conn
	Principal auth.Principal
	Ctx       context.Context
}

// AcceptTicket upgrades the request and authenticates it with the first frame:
// {"type":"auth","ticket":"..."} within 5 s. The ticket must match scope. Host
// and Origin were already validated by auth.Protect before this runs; the
// upgrade's own origin check is skipped for that reason.
func AcceptTicket(w http.ResponseWriter, r *http.Request, issuer *TicketIssuer, scope string) (*Conn, error) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(MaxFrameBytes)

	readCtx, cancel := context.WithTimeout(context.Background(), authFrameTimeout)
	defer cancel()
	typ, msg, err := c.Read(readCtx)
	if err != nil {
		c.Close(websocket.StatusPolicyViolation, "auth frame required")
		return nil, err
	}
	var f struct {
		Type   string `json:"type"`
		Ticket string `json:"ticket"`
	}
	if typ != websocket.MessageText || json.Unmarshal(msg, &f) != nil || f.Type != "auth" {
		c.Close(websocket.StatusPolicyViolation, "auth frame required")
		return nil, errors.New("ws: first frame must be {\"type\":\"auth\",\"ticket\":...}")
	}
	p, err := issuer.Redeem(f.Ticket, scope)
	if err != nil {
		c.Close(websocket.StatusPolicyViolation, "unauthorized")
		return nil, err
	}
	return &Conn{Conn: c, Principal: p, Ctx: c.CloseRead(context.Background())}, nil
}

// WriteJSON sends v as one text frame.
func WriteJSON(ctx context.Context, c *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.Write(ctx, websocket.MessageText, b)
}

// TicketHandler serves POST /ws-ticket over authenticated HTTP. It authorizes
// the requested scope (events: any principal; console:<id>: the instance
// matrix) and mints a one-time ticket for it.
type TicketHandler struct {
	Tickets   *TicketIssuer
	Instances InstanceService
}

// Serve mints a ticket.
func (h *TicketHandler) Serve(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		http.Error(w, "UNAUTHORIZED", http.StatusUnauthorized)
		return
	}
	var req struct {
		Scope string `json:"scope"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "INVALID_REQUEST: scope required", http.StatusBadRequest)
		return
	}
	scope := req.Scope
	switch {
	case scope == "events":
	case strings.HasPrefix(scope, "console:"):
		id := strings.TrimPrefix(scope, "console:")
		if id == "" {
			http.Error(w, "INVALID_REQUEST: console scope needs an instance id", http.StatusBadRequest)
			return
		}
		if _, err := h.Instances.Get(auth.WithPrincipal(r.Context(), p), id); err != nil {
			writeAuthError(w, err)
			return
		}
	default:
		http.Error(w, "FORBIDDEN_SCOPE: unknown scope", http.StatusForbidden)
		return
	}
	tk, err := h.Tickets.Issue(p, scope)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(tk)
}

func writeAuthError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch auth.CodeOf(err) {
	case "UNAUTHORIZED":
		status = http.StatusUnauthorized
	case "FORBIDDEN", "FORBIDDEN_SCOPE":
		status = http.StatusForbidden
	case "FORBIDDEN_OWNER", "NOT_FOUND":
		status = http.StatusNotFound
	case "INVALID_STATE":
		status = http.StatusConflict
	case "INVALID_REQUEST", "VALIDATION", "PATH_ESCAPE":
		status = http.StatusBadRequest
	}
	http.Error(w, err.Error(), status)
}
