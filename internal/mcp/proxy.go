// Package mcp is the stdio MCP proxy of the daemon API. It authenticates with
// one agent credential, registers an authoritative session at startup and
// exposes the design §16.3 tool set. Tool inputs never carry identity: owner,
// category, credential, session and migration come from the authenticated
// principal only.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// DaemonClient is the proxy's view of the daemon: authenticated HTTP calls
// tagged with the proxy's session.
type DaemonClient interface {
	// Authenticate installs the bearer token read from the credential file.
	Authenticate(token string)
	// RegisterSession opens the authoritative session and returns its id.
	RegisterSession(ctx context.Context, externalID string) (string, error)
	// CloseSession closes the session (best effort on stdio EOF).
	CloseSession(ctx context.Context, sessionID string) error
	// Call performs one daemon request with the session header attached.
	Call(ctx context.Context, method, path string, body any) ([]byte, error)
}

// DaemonError is one failed daemon call: the HTTP status and the API error
// code/message the daemon reported.
type DaemonError struct {
	Status  int
	Code    string
	Message string
	// Retryable reports whether retrying the same call might succeed
	// (timeouts, port contention, an unreachable daemon).
	Retryable bool
	// Diagnostics is optional server-supplied context.
	Diagnostics string
}

func (e *DaemonError) Error() string {
	msg := e.Message
	if e.Code != "" {
		msg = e.Code + ": " + e.Message
	}
	if e.Diagnostics != "" {
		msg += " (" + e.Diagnostics + ")"
	}
	return msg
}

// HTTPClient is the real DaemonClient over the loopback v1 API.
type HTTPClient struct {
	Base string
	HTTP *http.Client

	mu        sync.Mutex
	token     string
	sessionID string
}

// NewHTTPClient builds a client for base; hc nil means http.DefaultClient.
func NewHTTPClient(base string, hc *http.Client) *HTTPClient {
	return &HTTPClient{Base: strings.TrimRight(base, "/"), HTTP: hc}
}

// Authenticate installs the bearer token.
func (c *HTTPClient) Authenticate(token string) {
	c.mu.Lock()
	c.token = token
	c.mu.Unlock()
}

// SessionID is the registered session ("" before RegisterSession).
func (c *HTTPClient) SessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

// defaultHTTPTimeout bounds one daemon request. It must stay comfortably above
// the daemon's operation-wait cap (30 s): otherwise a maximum wait is aborted
// by the transport before the daemon can answer (#175).
const defaultHTTPTimeout = 45 * time.Second

func (c *HTTPClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: defaultHTTPTimeout}
}

// RegisterSession posts /sessions and remembers the returned id: every later
// request carries it as X-Mctest-Session.
func (c *HTTPClient) RegisterSession(ctx context.Context, externalID string) (string, error) {
	raw, err := c.call(ctx, http.MethodPost, "/api/v1/sessions", map[string]string{"external_id": externalID})
	if err != nil {
		return "", err
	}
	var sess struct{ ID string }
	if err := json.Unmarshal(raw, &sess); err != nil {
		return "", err
	}
	if sess.ID == "" {
		return "", fmt.Errorf("daemon returned no session id")
	}
	c.mu.Lock()
	c.sessionID = sess.ID
	c.mu.Unlock()
	return sess.ID, nil
}

// CloseSession posts /sessions/{id}/close.
func (c *HTTPClient) CloseSession(ctx context.Context, sessionID string) error {
	_, err := c.call(ctx, http.MethodPost, "/api/v1/sessions/"+sessionID+"/close", nil)
	return err
}

// Call performs one request with the session header attached.
func (c *HTTPClient) Call(ctx context.Context, method, path string, body any) ([]byte, error) {
	return c.call(ctx, method, path, body)
}

// maxAttempts bounds the retries of a call the daemon marked retryable.
const maxAttempts = 3

// call runs callOnce and retries with bounded backoff while the daemon's error
// envelope says the same request might succeed. Only idempotent methods are
// retried automatically: a retryable TIMEOUT on a POST can arrive after the
// daemon already performed the action, so repeating it could duplicate it.
func (c *HTTPClient) call(ctx context.Context, method, path string, body any) ([]byte, error) {
	retryable := method == http.MethodGet || method == http.MethodHead
	for attempt := 0; ; attempt++ {
		data, err := c.callOnce(ctx, method, path, body)
		if err == nil {
			return data, nil
		}
		var de *DaemonError
		if !retryable || attempt == maxAttempts-1 || !errors.As(err, &de) || !de.Retryable {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(100<<attempt) * time.Millisecond):
		}
	}
}

func (c *HTTPClient) callOnce(ctx context.Context, method, path string, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, rd)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.sessionID != "" {
		req.Header.Set("X-Mctest-Session", c.sessionID)
	}
	c.mu.Unlock()
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("DAEMON_UNREACHABLE: %w", err)
	}
	defer resp.Body.Close()
	// Read one byte past the cap: exactly at the cap the body may have been
	// complete, past it the response was truncated and any JSON would be
	// garbage, so fail with the reason instead of a bare decode error.
	const maxResponseBytes = 4 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxResponseBytes {
		return nil, fmt.Errorf("daemon response exceeds %d bytes and was truncated; narrow the request (smaller limit or query)", maxResponseBytes)
	}
	if resp.StatusCode >= 300 {
		// The daemon answers with the §6.2 JSON envelope; fall back to parsing
		// plain "CODE: message" text from older responses.
		de := &DaemonError{Status: resp.StatusCode}
		var env struct {
			Code        string `json:"code"`
			Message     string `json:"message"`
			Retryable   bool   `json:"retryable"`
			Diagnostics string `json:"diagnostics"`
		}
		if err := json.Unmarshal(data, &env); err == nil && env.Code != "" {
			de.Code, de.Message = env.Code, env.Message
			de.Retryable, de.Diagnostics = env.Retryable, env.Diagnostics
		} else {
			msg := strings.TrimSpace(string(data))
			if msg == "" {
				msg = resp.Status
			}
			if code, rest, ok := strings.Cut(msg, ": "); ok && isErrorCode(code) {
				de.Code, de.Message = code, rest
			} else {
				de.Message = msg
			}
		}
		return nil, de
	}
	return data, nil
}

func isErrorCode(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z') && r != '_' && !(r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// Run serves the MCP stdio protocol on in/out until EOF or ctx ends. It reads
// credFile (when non-empty) for the agent token, registers a session first and
// closes it best-effort on exit.
func Run(ctx context.Context, in io.Reader, out io.Writer, client DaemonClient, credFile string) error {
	if credFile != "" {
		b, err := os.ReadFile(credFile)
		if err != nil {
			return err
		}
		client.Authenticate(strings.TrimSpace(string(b)))
	}
	sessionID, err := client.RegisterSession(ctx, os.Getenv("OPENCODE_SESSION_ID"))
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = client.CloseSession(closeCtx, sessionID)
	}()

	s := sdk.NewServer(&sdk.Implementation{Name: "mctest", Version: "0.1"}, nil)
	registerTools(s, client)
	transport := &sdk.IOTransport{Reader: io.NopCloser(in), Writer: nopWriteCloser{out}}
	return s.Run(ctx, transport)
}

// nopWriteCloser adapts an io.Writer to the transport's io.WriteCloser.
type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
