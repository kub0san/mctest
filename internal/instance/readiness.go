package instance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/hub"
)

// CheckCategory classifies a readiness check: a Required failure blocks
// READY, an Optional failure is a warning, and Integration checks never block.
type CheckCategory string

const (
	Required    CheckCategory = "required"
	Optional    CheckCategory = "optional"
	Integration CheckCategory = "integration"
)

// Status is one check's result.
type Status string

const (
	StatusPass Status = "pass"
	StatusFail Status = "fail"
	StatusWarn Status = "warn"
)

// Outcome is one readiness check's categorized result.
type Outcome struct {
	Check    string        `json:"check"`
	Category CheckCategory `json:"category"`
	Status   Status        `json:"status"`
	Detail   string        `json:"detail,omitempty"`
}

// Ready reports whether every Required outcome passed.
func Ready(outcomes []Outcome) bool {
	for _, o := range outcomes {
		if o.Category == Required && o.Status != StatusPass {
			return false
		}
	}
	return true
}

// PluginSpec is one installed plugin the log must prove enabled. Category is
// Required for bridges and deployed project jars, Optional for utility plugins.
type PluginSpec struct {
	Name        string
	Category    CheckCategory
	Depends     []string
	SoftDepends []string
}

// BridgeSpec is one integration bridge to probe once the server has booted.
// Kind is "http" (any HTTP response is healthy) or "websocket" (a 101
// handshake is required). A bare TCP connect is never enough.
type BridgeSpec struct {
	Name     string
	Category CheckCategory
	Enabled  bool
	Port     int
	Kind     string
}

// CraftwireSpec is the shared-hub handshake probe. It is Integration: a
// failure is a warning, never a READY blocker.
type CraftwireSpec struct {
	Enabled      bool
	HubURL       string
	InstanceName string
}

// ReadinessConfig is the per-run readiness policy.
type ReadinessConfig struct {
	StartupTimeout time.Duration
	Stabilization  time.Duration
	PollInterval   time.Duration
	ProbeTimeout   time.Duration
	Plugins        []PluginSpec
	Bridges        []BridgeSpec
	Craftwire      CraftwireSpec
}

// Readiness assesses one STARTING instance against its log, plugins and
// bridges. The zero-value seams are production defaults.
type Readiness struct {
	cfg ReadinessConfig

	// Alive reports whether the process is still running. Nil means assumed
	// alive (tests that only exercise log parsing).
	Alive func() bool
	// ExitCode reports the exit code once the process has exited.
	ExitCode func() (int, bool)
	// Console writes one command to the server console, when attached.
	Console func(command string) error
	// Now and Sleep are test seams; nil means real time.
	Now   func() time.Time
	Sleep func(time.Duration)
}

// NewReadiness builds a readiness run from cfg.
func NewReadiness(cfg ReadinessConfig) *Readiness {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 100 * time.Millisecond
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = 180 * time.Second
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = 2 * time.Second
	}
	return &Readiness{cfg: cfg}
}

func (r *Readiness) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Readiness) sleep(ctx context.Context, d time.Duration) error {
	if r.Sleep != nil {
		r.Sleep(d)
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// LogMark is the log position recorded at process spawn: the file identity and
// byte offset. Identity (not just size) makes rotation detection reliable.
type LogMark struct {
	Name   string
	Offset int64
	info   os.FileInfo
}

// logPathFor is the server's latest.log under the instance's server\ dir.
func logPathFor(inst Instance) string {
	return filepath.Join(inst.WorkingDir(""), "logs", "latest.log")
}

// markLog records the current end of path (a missing file is offset 0).
func markLog(path string) (LogMark, error) {
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return LogMark{Name: filepath.Base(path)}, nil
	}
	if err != nil {
		return LogMark{}, err
	}
	return LogMark{Name: filepath.Base(path), Offset: st.Size(), info: st}, nil
}

// MarkLog records the current end of an instance's latest.log: a later
// assessment only reads lines produced after this point.
func MarkLog(inst Instance) (LogMark, error) { return markLog(logPathFor(inst)) }

// logTail follows one rotating log file from a mark. It only ever returns
// complete lines: a truncated trailing line waits for its newline, and a
// rotated or truncated file restarts at offset 0 instead of misreading bytes.
type logTail struct {
	path    string
	mark    LogMark
	pending []byte
	// prefix is the first bytes of the file at the last poll; a change means
	// the file was truncated in place and regrew past the old offset (#75).
	prefix []byte
}

// logPrefixBytes is how much of the file start is kept for truncation checks.
const logPrefixBytes = 64

func readLogPrefix(f *os.File, size int64) []byte {
	n := int64(logPrefixBytes)
	if size < n {
		n = size
	}
	if n <= 0 {
		return nil
	}
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	return buf
}

func newLogTail(path string, mark LogMark) *logTail { return &logTail{path: path, mark: mark} }

func (t *logTail) poll() ([]string, error) {
	// Open BEFORE stat so the identity and size belong to the handle being
	// read: rotation between stat and open cannot make us read the new file
	// at the old offset (#75).
	f, err := os.Open(t.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	reset := false
	if t.mark.info != nil {
		switch {
		case !os.SameFile(t.mark.info, st):
			// Rotation: latest.log is a brand-new file; old bytes are history.
			reset = true
		case st.Size() < t.mark.Offset:
			// Truncated in place.
			reset = true
		case len(t.prefix) > 0:
			// Truncated and regrown past the old offset: the leading bytes
			// changed even though the size did not shrink.
			cur := readLogPrefix(f, st.Size())
			if len(cur) < len(t.prefix) || !bytes.Equal(cur[:len(t.prefix)], t.prefix) {
				reset = true
			}
		}
	}
	if reset {
		t.mark.Offset = 0
		t.pending = nil
		t.prefix = nil
	}
	t.mark.info = st
	if st.Size() > 0 {
		cur := readLogPrefix(f, st.Size())
		if len(t.prefix) == 0 || (len(t.prefix) < logPrefixBytes && len(cur) >= len(t.prefix)) {
			t.prefix = cur
		}
	}
	if st.Size() == t.mark.Offset {
		return nil, nil
	}
	if _, err := f.Seek(t.mark.Offset, io.SeekStart); err != nil {
		return nil, err
	}
	buf := make([]byte, st.Size()-t.mark.Offset)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	t.mark.Offset += int64(n)
	data := append(t.pending, buf[:n]...)
	var lines []string
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		lines = append(lines, strings.TrimRight(string(data[:i]), "\r"))
		data = data[i+1:]
	}
	t.pending = append([]byte(nil), data...)
	return lines, nil
}

// Evidence patterns. Plugin names may appear bracketed, bare, or as a jar
// filename with its version; NormalizePluginName folds all three.
var (
	bracketRe = regexp.MustCompile(`\[([^\]]+)\]`)
	enableRe  = regexp.MustCompile(`(?:Enabling|Loading|Enabled|Loaded)\s+(?:server plugin\s+)?([A-Za-z0-9_.\-]+)`)
	// "Loaded 5 recipes/characters" is a count, not a plugin enable line.
	loadedCountRe     = regexp.MustCompile(`Loaded \d+`)
	disableRe         = regexp.MustCompile(`(?:Disabling|Unloading)\s+(?:plugin\s+)?([A-Za-z0-9_.\-]+)`)
	couldNotLoadRe    = regexp.MustCompile(`Could not load plugin ['"]([^'"]+)['"]`)
	errorEnablingRe   = regexp.MustCompile(`(?:Error occurred while enabling|Failed to enable)\s+([A-Za-z0-9_.\-]+)`)
	severityRe        = regexp.MustCompile(`\b(SEVERE|ERROR|FATAL)\b`)
	fullDoneRe        = regexp.MustCompile(`(?:^|\]:\s*)Done \(\d+(?:\.\d+)?s\)!`)
	listResponseRe    = regexp.MustCompile(`(?:^|\]:\s*)There are (\d+) of a max of (\d+) players online:?\s*(.*)`)
	pluginsResponseRe = regexp.MustCompile(`(?i)(?:^|\]:\s*)(?:Server )?Plugins \(\d+\):\s*(.*)$`)
	versionSuffixRe   = regexp.MustCompile(`(?i)^(.*?)[-_ ]v?\d+(?:[._-].*)?$`)
)

// NormalizePluginName folds [Essentials], Essentials and essentials-2.19 to
// one key: strip brackets, lowercase, drop a trailing version.
func NormalizePluginName(s string) string {
	s = strings.ToLower(strings.Trim(strings.TrimSpace(s), "[]"))
	s = strings.ReplaceAll(s, " ", "")
	if m := versionSuffixRe.FindStringSubmatch(s); m != nil && m[1] != "" {
		s = m[1]
	}
	return strings.TrimRight(s, "-_.")
}

func (r *Readiness) specFor(raw string) (PluginSpec, bool) {
	n := NormalizePluginName(raw)
	if n == "" {
		return PluginSpec{}, false
	}
	for _, sp := range r.cfg.Plugins {
		if NormalizePluginName(sp.Name) == n {
			return sp, true
		}
	}
	return PluginSpec{}, false
}

type readinessState struct {
	booted      bool
	bootedAt    time.Time
	ambiguous   string
	listSent    bool
	listSentAt  time.Time
	responsive  bool
	enabled     map[string]time.Time
	failed      map[string]string
	diagnostics []string
}

// Assess follows the log from spawn until the run is READY, failed or timed
// out. It returns every check's categorized outcome; a nil error means READY.
func (r *Readiness) Assess(ctx context.Context, inst Instance, spawn LogMark) ([]Outcome, error) {
	tail := newLogTail(logPathFor(inst), spawn)
	run := &readinessState{enabled: map[string]time.Time{}, failed: map[string]string{}}
	deadline := r.now().Add(r.cfg.StartupTimeout)
	var lastLines []string
	for {
		lines, err := tail.poll()
		if err != nil {
			run.diagnostics = append(run.diagnostics, "log read: "+err.Error())
		}
		for _, line := range lines {
			lastLines = keepLast(lastLines, line, 40)
			r.ingest(run, line)
			if run.booted && run.bootedAt.IsZero() {
				run.bootedAt = r.now()
			}
		}

		if r.Alive != nil && !r.Alive() {
			code, known := 0, false
			if r.ExitCode != nil {
				code, known = r.ExitCode()
			}
			out := r.evaluate(run, true, code, known)
			msg := "server exited during startup"
			if known {
				msg += fmt.Sprintf(" (exit code %d)", code)
			}
			return out, auth.Coded("START_FAILED", "%s%s", msg, tailText(lastLines))
		}

		now := r.now()
		if run.booted && !run.listSent && r.Console != nil {
			// Liveness beyond Done (: the console must answer a list query,
			// and the plugins query gives the enabled list evidence (#78).
			_ = r.Console("list")
			_ = r.Console("plugins")
			run.listSent = true
			run.listSentAt = now
		}
		if !run.bootedAt.IsZero() && now.Sub(run.bootedAt) >= r.cfg.Stabilization {
			// Wait for the list reply (bounded) before judging responsiveness.
			if r.Console != nil && !run.responsive && now.Sub(run.listSentAt) < r.cfg.ProbeTimeout {
				if err := r.sleep(ctx, r.cfg.PollInterval); err != nil {
					return nil, err
				}
				continue
			}
			out := r.evaluate(run, false, 0, false)
			if Ready(out) {
				return out, nil
			}
			if r.hardFailure(out) {
				return out, auth.Coded("READINESS_FAILED", "required readiness checks failed%s", tailText(lastLines))
			}
		}
		if now.After(deadline) {
			out := r.evaluate(run, false, 0, false)
			return out, auth.Coded("TIMEOUT", "startup did not complete within %s%s", r.cfg.StartupTimeout, tailText(lastLines))
		}
		if err := r.sleep(ctx, r.cfg.PollInterval); err != nil {
			return nil, err
		}
	}
}

func keepLast(lines []string, line string, max int) []string {
	lines = append(lines, line)
	if len(lines) > max {
		lines = lines[len(lines)-max:]
	}
	return lines
}

func tailText(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return "\nlog tail:\n" + strings.Join(lines, "\n")
}

// ingest folds one log line into the run's evidence.
func (r *Readiness) ingest(run *readinessState, line string) {
	if strings.Contains(line, "Done (") {
		if fullDoneRe.MatchString(line) {
			run.booted = true
		} else if run.ambiguous == "" {
			run.ambiguous = line // bare "Done (" is not proof: never guess READY
		}
	}
	// A list reply only proves the console answered if the query had been
	// sent before the line arrived (#76); anchored to the server's reply.
	if run.listSent && listResponseRe.MatchString(line) {
		run.responsive = true
	}
	if m := pluginsResponseRe.FindStringSubmatch(line); m != nil {
		// Console plugins response (level 1 evidence, #78): mark every listed
		// plugin enabled, keeping log regexes as fallback for plugins whose
		// enable line is not recognized.
		for _, name := range strings.Split(m[1], ",") {
			name = strings.TrimSpace(name)
			if name != "" {
				r.enable(run, name)
			}
		}
	}

	// Bracket names are the log framework's plugin tag ([Essentials] ...).
	var bracketNames []string
	for _, m := range bracketRe.FindAllStringSubmatch(line, -1) {
		if _, ok := r.specFor(m[1]); ok {
			bracketNames = append(bracketNames, m[1])
		}
	}

	if m := enableRe.FindStringSubmatch(line); m != nil && !loadedCountRe.MatchString(line) {
		r.enable(run, m[1])
		for _, b := range bracketNames {
			r.enable(run, b)
		}
	}
	if m := disableRe.FindStringSubmatch(line); m != nil {
		r.fail(run, m[1], "disabled: "+line)
		for _, b := range bracketNames {
			r.fail(run, b, "disabled: "+line)
		}
	}
	if m := couldNotLoadRe.FindStringSubmatch(line); m != nil {
		r.fail(run, m[1], line)
	}
	if m := errorEnablingRe.FindStringSubmatch(line); m != nil {
		r.fail(run, m[1], line)
	}
	if severityRe.MatchString(line) {
		attributed := false
		for _, b := range bracketNames {
			r.fail(run, b, line)
			attributed = true
		}
		if !attributed {
			// Unattributed SEVEREs are diagnostics, never a READY decision.
			run.diagnostics = append(run.diagnostics, line)
		}
	}
}

func (r *Readiness) enable(run *readinessState, raw string) {
	sp, ok := r.specFor(raw)
	n := NormalizePluginName(raw)
	if ok {
		n = NormalizePluginName(sp.Name)
	}
	if _, seen := run.enabled[n]; seen && run.failed[n] == "" {
		return
	}
	// Record the enable even for a plugin outside cfg.Plugins so a configured
	// plugin's dependency on it can be satisfied (#77), and re-evaluate when a
	// later enable arrives after a dependency failure instead of deduping it.
	run.enabled[n] = r.now()
	delete(run.failed, n)
	if !ok {
		return
	}
	for _, dep := range sp.Depends {
		dn := NormalizePluginName(dep)
		if dsp, ok := r.specFor(dep); ok {
			dn = NormalizePluginName(dsp.Name)
		}
		if _, ok := run.enabled[dn]; !ok {
			run.failed[n] = fmt.Sprintf("enabled before required dependency %s", dn)
			return
		}
	}
}

func (r *Readiness) fail(run *readinessState, raw, reason string) {
	sp, ok := r.specFor(raw)
	if !ok {
		run.diagnostics = append(run.diagnostics, reason)
		return
	}
	run.failed[NormalizePluginName(sp.Name)] = reason
}

// evaluate builds the full outcome set for the current evidence.
func (r *Readiness) evaluate(run *readinessState, exited bool, code int, codeKnown bool) []Outcome {
	out := []Outcome{{Check: "process", Category: Required, Status: StatusPass}}
	if exited {
		detail := "process exited"
		if codeKnown {
			detail = fmt.Sprintf("process exited (exit code %d)", code)
		}
		out[0] = Outcome{Check: "process", Category: Required, Status: StatusFail, Detail: detail}
	}

	boot := Outcome{Check: "booted", Category: Required, Status: StatusPass}
	switch {
	case run.booted:
	case run.ambiguous != "":
		boot.Status, boot.Detail = StatusFail, "ambiguous boot evidence: "+run.ambiguous
	default:
		boot.Status, boot.Detail = StatusFail, "startup timeout: no Done ( in new log bytes"
	}
	out = append(out, boot)

	resp := Outcome{Check: "responsive", Category: Required, Status: StatusPass}
	if !run.booted {
		resp.Status, resp.Detail = StatusFail, "server has not booted"
	} else if r.Console == nil {
		resp.Category = Optional
		resp.Status, resp.Detail = StatusWarn, "console not attached: responsiveness unproven"
	} else if !run.responsive {
		// The list round-trip proves the console channel, not that the server is
		// healthy: a server whose log reached Done ( is booted and alive even if
		// its console never answers (piped stdin is not always consumed on
		// Windows). Report the missing proof honestly as a warning instead of
		// turning a booted instance FAILED.
		resp.Category = Optional
		resp.Status, resp.Detail = StatusWarn, "no console list response after Done (; console liveness unproven"
	}
	out = append(out, resp)

	for _, sp := range r.cfg.Plugins {
		n := NormalizePluginName(sp.Name)
		o := Outcome{Check: "plugin:" + n, Category: sp.Category}
		if reason, bad := run.failed[n]; bad {
			o.Status, o.Detail = StatusFail, reason
		} else if _, ok := run.enabled[n]; ok {
			o.Status = StatusPass
		} else if sp.Category == Required {
			o.Status, o.Detail = StatusFail, "no enable evidence in the log"
		} else {
			o.Status, o.Detail = StatusWarn, "no enable evidence in the log"
		}
		out = append(out, o)
	}
	for _, b := range r.cfg.Bridges {
		if !b.Enabled {
			continue
		}
		out = append(out, r.probeBridge(b))
	}
	out = append(out, r.craftwireOutcome())
	for _, d := range run.diagnostics {
		out = append(out, Outcome{Check: "diagnostics", Category: Optional, Status: StatusWarn, Detail: d})
	}
	return out
}

// hardFailure reports Required failures that waiting cannot fix: a plugin
// that explicitly errored/disabled, or a bridge that does not speak its
// protocol. A booted server whose console never answered is a warning, not a
// hard failure (see evaluate).
func (r *Readiness) hardFailure(out []Outcome) bool {
	for _, o := range out {
		if o.Category != Required || o.Status != StatusFail {
			continue
		}
		if strings.HasPrefix(o.Check, "plugin:") && !strings.Contains(o.Detail, "dependency") {
			// A plugin may still enable later; only explicit failures are final.
			if _, bad := pluginFailureDetail(o.Detail); bad {
				return true
			}
			continue
		}
		if strings.HasPrefix(o.Check, "bridge:") {
			return true
		}
	}
	return false
}

func pluginFailureDetail(detail string) (string, bool) {
	if strings.HasPrefix(detail, "disabled:") || strings.Contains(detail, "Could not load") ||
		strings.Contains(detail, "Error occurred") || strings.Contains(detail, "Failed to enable") ||
		strings.Contains(detail, "SEVERE") || strings.Contains(detail, "ERROR") {
		return detail, true
	}
	return "", false
}

func (r *Readiness) probeBridge(b BridgeSpec) Outcome {
	o := Outcome{Check: "bridge:" + b.Name, Category: b.Category, Status: StatusPass}
	var err error
	if b.Kind == "websocket" {
		err = r.probeWebSocket(b.Port)
	} else {
		err = r.probeHTTP(b.Port)
	}
	if err != nil {
		o.Status, o.Detail = StatusFail, err.Error()
	}
	return o
}

// probeHTTP accepts any HTTP response: the bridge proves it speaks HTTP, not
// that a particular route exists.
func (r *Readiness) probeHTTP(port int) error {
	client := &http.Client{Timeout: r.cfg.ProbeTimeout}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
	if err != nil {
		return fmt.Errorf("no HTTP response on port %d within %s: %w", port, r.cfg.ProbeTimeout, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
}

// probeWebSocket checks that the bridge port accepts a connection. Design 15
// requires only port-accepts-connection: an authenticated bridge that rejects
// an anonymous handshake is still listening (#76).
func (r *Readiness) probeWebSocket(port int) error {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	conn, err := net.DialTimeout("tcp", addr, r.cfg.ProbeTimeout)
	if err != nil {
		return fmt.Errorf("websocket dial %s: %w", addr, err)
	}
	_ = conn.Close()
	return nil
}

// craftwireOutcome probes the shared hub. Its failure is always a warning:
// Integration checks never block READY (§15).
func (r *Readiness) craftwireOutcome() Outcome {
	o := Outcome{Check: "craftwire", Category: Integration}
	cw := r.cfg.Craftwire
	if !cw.Enabled {
		o.Status, o.Detail = StatusWarn, "craftwire hub disabled"
		return o
	}
	if cw.InstanceName == "" {
		o.Status, o.Detail = StatusWarn, "craftwire instance name is empty"
		return o
	}
	// Reuse the exact MCP list_instances handshake instead of a substring
	// match: "1-ab" must not be satisfied by "1-abc" (#77).
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.ProbeTimeout)
	defer cancel()
	names, err := hub.ListInstances(ctx, cw.HubURL, "")
	if err != nil {
		o.Status, o.Detail = StatusWarn, "hub handshake failed: "+err.Error()
		return o
	}
	listed := false
	for _, n := range names {
		if n == cw.InstanceName {
			listed = true
			break
		}
	}
	if !listed {
		o.Status, o.Detail = StatusWarn, "instance "+cw.InstanceName+" not listed by the hub"
		return o
	}
	o.Status = StatusPass
	return o
}
