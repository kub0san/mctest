package daemon

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"mctest/internal/daemon/auth"
	"mctest/internal/daemon/hub"
	"mctest/internal/daemon/ws"
	"mctest/internal/instance"
	"mctest/internal/provision"
	"mctest/internal/store"
)

// CheckStatus is one doctor check's outcome: OK, a WARN for degraded or
// unverifiable dependencies, or a FAIL for something that is broken.
type CheckStatus string

const (
	CheckOK   CheckStatus = "OK"
	CheckWARN CheckStatus = "WARN"
	CheckFAIL CheckStatus = "FAIL"
)

// Check is one doctor result line.
type Check struct {
	Name   string      `json:"name"`
	Status CheckStatus `json:"status"`
	Detail string      `json:"detail"`
}

// DoctorReport aggregates the checks for one instance (or the whole daemon
// when InstanceID is empty). Status is the worst check status.
type DoctorReport struct {
	InstanceID string      `json:"instance_id,omitempty"`
	Status     CheckStatus `json:"status"`
	Checks     []Check     `json:"checks"`
}

// LogChunk is one bounded page of a log search. NextCursor is the byte offset
// to pass to the next call; Done means the file was exhausted.
type LogChunk struct {
	Lines      []string `json:"lines"`
	NextCursor int64    `json:"next_cursor"`
	Done       bool     `json:"done"`
}

const (
	// logSearchDefaultLines bounds one search page when the caller gives no
	// limit (design §16.3: default 200, max 2000).
	logSearchDefaultLines = 200
	// logSearchMaxLines is the hard cap for one page.
	logSearchMaxLines = 2000
	// hubCheckTimeout bounds the hub handshake so a stuck listener cannot hang
	// the doctor.
	hubCheckTimeout = 3 * time.Second
)

// Diagnostics is the read-only health surface: the doctor checks and bounded
// log search over the daemon's own state. The daemon fills the fields; tests
// inject the seams.
type Diagnostics struct {
	Store        *store.Store
	Hub          *hub.Hub
	Java         *provision.JavaMgr
	Ports        *instance.PortManager
	DataRoot     string
	DiskBudgetGB int

	// BindTest checks whether a port is free (default instance.BindTest).
	BindTest func(port int) error
	// DiskFree reports free bytes on a volume (default: the OS call).
	DiskFree func(dir string) (uint64, error)
}

// Doctor runs every check and returns them in a fixed order. It never fails:
// a broken dependency is a FAIL check, not an error. When instanceID is set,
// the global checks are followed by the checks scoped to that instance.
func (d *Diagnostics) Doctor(ctx context.Context, instanceID string) (DoctorReport, error) {
	checks := []Check{
		d.checkDBIntegrity(),
		d.checkPorts(ctx),
		d.checkJava(),
		d.checkHub(ctx),
		d.checkDisk(),
	}
	if instanceID != "" {
		checks = append(checks, d.checkInstance(ctx, instanceID)...)
	}
	rep := DoctorReport{InstanceID: instanceID, Checks: checks}
	rep.Status = CheckOK
	for _, c := range rep.Checks {
		switch c.Status {
		case CheckFAIL:
			rep.Status = CheckFAIL
		case CheckWARN:
			if rep.Status == CheckOK {
				rep.Status = CheckWARN
			}
		}
	}
	return rep, nil
}

func (d *Diagnostics) checkDBIntegrity() Check {
	c := Check{Name: "db_integrity"}
	if d.Store == nil {
		c.Status, c.Detail = CheckWARN, "store not configured"
		return c
	}
	if err := d.Store.IntegrityCheck(); err != nil {
		c.Status, c.Detail = CheckFAIL, "PRAGMA integrity_check: "+err.Error()
		return c
	}
	c.Status, c.Detail = CheckOK, "PRAGMA integrity_check passed"
	return c
}

// checkPorts bind-tests the slot ports of every running instance (their own
// server is expected to hold them) or the global slot when nothing runs.
func (d *Diagnostics) checkPorts(ctx context.Context) Check {
	c := Check{Name: "ports"}
	if d.Store == nil {
		c.Status, c.Detail = CheckWARN, "store not configured"
		return c
	}
	bind := d.BindTest
	if bind == nil {
		bind = instance.BindTest
	}

	type owned struct {
		id   string
		slot instance.Slot
	}
	var running []owned
	rows, err := d.Store.DB().QueryContext(ctx, `SELECT i.id, p.game, p.devmcp, p.paperws
		FROM instances i JOIN ports p ON p.instance_id = i.id
		WHERE i.state IN ('READY','STARTING') ORDER BY i.id`)
	if err != nil {
		c.Status, c.Detail = CheckFAIL, "list running instances: "+err.Error()
		return c
	}
	for rows.Next() {
		var o owned
		if err := rows.Scan(&o.id, &o.slot.Game, &o.slot.DevMCP, &o.slot.PaperWS); err == nil {
			running = append(running, o)
		}
	}
	rows.Close()

	var problems, checked []string
	test := func(owner string, port int, role string, mustBeHeld bool) {
		if port == 0 {
			return
		}
		checked = append(checked, fmt.Sprintf("%s %s %d", owner, role, port))
		held := bind(port) != nil
		switch {
		case mustBeHeld && !held:
			problems = append(problems, fmt.Sprintf("%s %s port %d is free while the instance is running", owner, role, port))
		case !mustBeHeld && held:
			problems = append(problems, fmt.Sprintf("%s %s port %d is held by another process", owner, role, port))
		}
	}

	if len(running) == 0 {
		var s instance.Slot
		err := d.Store.DB().QueryRowContext(ctx, `SELECT instance_id, game, devmcp, paperws FROM ports WHERE slot = 0`).
			Scan(&s.InstanceID, &s.Game, &s.DevMCP, &s.PaperWS)
		if errors.Is(err, sql.ErrNoRows) {
			c.Status, c.Detail = CheckOK, "no running instances and no global reservation"
			return c
		}
		if err != nil {
			c.Status, c.Detail = CheckFAIL, "read global slot: "+err.Error()
			return c
		}
		test(s.InstanceID, s.Game, "game", false)
		test(s.InstanceID, s.DevMCP, "DeveloperMCP", false)
		test(s.InstanceID, s.PaperWS, "PaperWS", false)
	} else {
		for _, o := range running {
			test(o.id, o.slot.Game, "game", true)
			test(o.id, o.slot.DevMCP, "DeveloperMCP", true)
			test(o.id, o.slot.PaperWS, "PaperWS", true)
		}
	}

	pool := ""
	if d.Ports != nil {
		pool = fmt.Sprintf(" (pool of %d slots)", d.Ports.Size())
	}
	if len(problems) > 0 {
		c.Status, c.Detail = CheckWARN, strings.Join(problems, "; ")+pool
		return c
	}
	c.Status, c.Detail = CheckOK, fmt.Sprintf("%d port(s) checked%s", len(checked), pool)
	return c
}

func (d *Diagnostics) checkJava() Check {
	c := Check{Name: "java"}
	if d.Java == nil {
		c.Status, c.Detail = CheckWARN, "java manager not configured"
		return c
	}
	runtimes, err := d.Java.Detect()
	if err != nil {
		c.Status, c.Detail = CheckFAIL, "detect JDKs: "+err.Error()
		return c
	}
	if len(runtimes) == 0 {
		c.Status, c.Detail = CheckFAIL, "no JDK found under the configured search paths"
		return c
	}
	majors := make([]string, 0, len(runtimes))
	for _, rt := range runtimes {
		majors = append(majors, fmt.Sprintf("%d", rt.Major))
	}
	sort.Strings(majors)
	c.Status, c.Detail = CheckOK, fmt.Sprintf("%d JDK(s) found: majors %s", len(runtimes), strings.Join(majors, ", "))
	return c
}

// checkHub reports the Craftwire hub. An unavailable hub is a WARN, never a
// FAIL: instances can still run without it.
func (d *Diagnostics) checkHub(parent context.Context) Check {
	c := Check{Name: "hub"}
	if d.Hub == nil {
		c.Status, c.Detail = CheckWARN, "hub not configured"
		return c
	}
	ctx, cancel := context.WithTimeout(parent, hubCheckTimeout)
	defer cancel()
	st := d.Hub.Status(ctx)
	switch {
	case !st.Listening:
		c.Status, c.Detail = CheckWARN, "hub is not listening on port "+fmt.Sprint(st.Port)
		if st.Detail != "" {
			c.Detail += ": " + st.Detail
		}
	case !st.Compatible:
		c.Status, c.Detail = CheckWARN, fmt.Sprintf("hub %s on port %d is incompatible", st.Version, st.Port)
		if st.Detail != "" {
			c.Detail += ": " + st.Detail
		}
	default:
		c.Status, c.Detail = CheckOK, fmt.Sprintf("hub %s on port %d, %d instance(s), owned=%t",
			st.Version, st.Port, len(st.Instances), st.Owned)
	}
	return c
}

func (d *Diagnostics) checkDisk() Check {
	c := Check{Name: "disk_budget"}
	free := d.DiskFree
	if free == nil {
		free = defaultDiskFree
	}
	dir := d.DataRoot
	if dir == "" {
		dir = "."
	}
	n, err := free(dir)
	if err != nil {
		c.Status, c.Detail = CheckWARN, "free space unavailable: "+err.Error()
		return c
	}
	budget := uint64(d.DiskBudgetGB) << 30
	if n < budget {
		c.Status = CheckWARN
		c.Detail = fmt.Sprintf("%d GiB free, below the %d GiB budget", n>>30, d.DiskBudgetGB)
		return c
	}
	c.Status, c.Detail = CheckOK, fmt.Sprintf("%d GiB free, budget %d GiB", n>>30, d.DiskBudgetGB)
	return c
}

// defaultDiskFree reports free bytes on the volume holding dir.
func defaultDiskFree(dir string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free, total, avail uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &avail); err != nil {
		return 0, err
	}
	return avail, nil
}

// logTailBytes bounds the instance log scan: only the end of latest.log
// matters for recent failures, so a huge log is never loaded whole.
const logTailBytes = 256 << 10

// checkInstance runs the checks scoped to one instance: its row and mirror
// agree, its world and EULA files are in place, and its log has no recent
// SEVERE/ERROR lines. A missing row is a FAIL; the rest are WARNs because they
// block or degrade a start without breaking the daemon.
func (d *Diagnostics) checkInstance(ctx context.Context, instanceID string) []Check {
	if d.Store == nil {
		return []Check{{Name: "instance_state", Status: CheckWARN, Detail: "store not configured"}}
	}
	var state, dir string
	err := d.Store.DB().QueryRowContext(ctx,
		`SELECT state, COALESCE(dir,'') FROM instances WHERE id = ?`, instanceID).Scan(&state, &dir)
	if errors.Is(err, sql.ErrNoRows) {
		return []Check{{Name: "instance_state", Status: CheckFAIL, Detail: "instance not found"}}
	}
	if err != nil {
		return []Check{{Name: "instance_state", Status: CheckFAIL, Detail: "read instance: " + err.Error()}}
	}
	inst := instance.Instance{ID: instanceID, State: instance.State(state), Dir: dir}
	serverDir := inst.WorkingDir(d.DataRoot)
	return []Check{
		d.checkInstanceState(inst),
		checkInstanceWorld(serverDir),
		checkInstanceEULA(serverDir),
		checkInstanceLog(serverDir),
	}
}

// checkInstanceState compares the authoritative row with the recovery mirror:
// a stale mirror is what a DB rebuild would resurrect.
func (d *Diagnostics) checkInstanceState(inst instance.Instance) Check {
	c := Check{Name: "instance_state"}
	m, err := instance.ReadMirror(instance.InstanceRoot(d.DataRoot, inst.ID, inst.Dir))
	if errors.Is(err, os.ErrNotExist) {
		c.Status, c.Detail = CheckOK, fmt.Sprintf("state %s; no mirror yet", inst.State)
		return c
	}
	if err != nil {
		c.Status, c.Detail = CheckWARN, "mirror unreadable: "+err.Error()
		return c
	}
	if m.ID != inst.ID || m.State != inst.State {
		c.Status = CheckWARN
		c.Detail = fmt.Sprintf("mirror says id %s state %s, database says id %s state %s",
			m.ID, m.State, inst.ID, inst.State)
		return c
	}
	c.Status, c.Detail = CheckOK, fmt.Sprintf("state %s agrees with the mirror", inst.State)
	return c
}

// checkInstanceWorld reports a missing world directory: the server regenerates
// it, but an instance that lost its world silently is worth an admin's look.
func checkInstanceWorld(serverDir string) Check {
	c := Check{Name: "instance_world"}
	world := filepath.Join(serverDir, "world")
	st, err := os.Stat(world)
	if err != nil {
		c.Status, c.Detail = CheckWARN, "world directory missing at "+world+": "+err.Error()
		return c
	}
	if !st.IsDir() {
		c.Status, c.Detail = CheckWARN, "world path is not a directory: "+world
		return c
	}
	c.Status, c.Detail = CheckOK, "world directory present"
	return c
}

// checkInstanceEULA reads the generated server/eula.txt: without eula=true the
// server refuses to start.
func checkInstanceEULA(serverDir string) Check {
	c := Check{Name: "instance_eula"}
	b, err := os.ReadFile(filepath.Join(serverDir, "eula.txt"))
	if err != nil {
		c.Status, c.Detail = CheckWARN, "eula.txt unreadable: "+err.Error()
		return c
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "eula=true" {
			c.Status, c.Detail = CheckOK, "EULA accepted"
			return c
		}
	}
	c.Status, c.Detail = CheckWARN, "EULA not accepted: the server will not start (mctest eula accept)"
	return c
}

// checkInstanceLog scans the tail of latest.log for SEVERE/ERROR lines.
func checkInstanceLog(serverDir string) Check {
	c := Check{Name: "instance_log"}
	path := filepath.Join(serverDir, "logs", "latest.log")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		c.Status, c.Detail = CheckOK, "no log yet"
		return c
	}
	if err != nil {
		c.Status, c.Detail = CheckWARN, "open log: "+err.Error()
		return c
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > logTailBytes {
		if _, err := f.Seek(-logTailBytes, io.SeekEnd); err != nil {
			c.Status, c.Detail = CheckWARN, "seek log: "+err.Error()
			return c
		}
	}
	var count int
	var last string
	br := bufio.NewReaderSize(f, 64*1024)
	for {
		line, n, err := ws.ReadBoundedLine(br, ws.MaxLogLineBytes)
		if n == 0 && err != nil {
			break
		}
		if strings.Contains(line, "[SEVERE]") || strings.Contains(line, "/ERROR]") {
			count++
			last = line
		}
		if err != nil {
			break
		}
	}
	if count > 0 {
		if len(last) > 300 {
			last = last[:300] + "..."
		}
		c.Status, c.Detail = CheckWARN, fmt.Sprintf("%d SEVERE/ERROR line(s), last: %s", count, last)
		return c
	}
	c.Status, c.Detail = CheckOK, "no SEVERE/ERROR lines"
	return c
}

// SearchLogs scans latest.log from cursor for a case-insensitive substring,
// returning at most limit matching lines per call. It streams the file and
// keeps every line bounded to 16 KiB, so a huge log is never loaded whole.
func (d *Diagnostics) SearchLogs(ctx context.Context, instanceID, query string, cursor int64, limit int) (LogChunk, error) {
	out := LogChunk{Lines: []string{}, NextCursor: cursor}
	if cursor < 0 {
		return out, auth.Coded("INVALID_REQUEST", "cursor must be non-negative")
	}
	if limit <= 0 {
		limit = logSearchDefaultLines
	}
	if limit > logSearchMaxLines {
		limit = logSearchMaxLines
	}
	if d.Store == nil {
		return out, errors.New("diagnostics: store not configured")
	}
	var dir string
	err := d.Store.DB().QueryRowContext(ctx, `SELECT COALESCE(dir,'') FROM instances WHERE id = ?`, instanceID).Scan(&dir)
	if errors.Is(err, sql.ErrNoRows) {
		return out, auth.Coded("NOT_FOUND", "instance not found")
	}
	if err != nil {
		return out, err
	}

	path := filepath.Join(instance.Instance{ID: instanceID, Dir: dir}.WorkingDir(d.DataRoot), "logs", "latest.log")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		out.Done = true
		return out, nil
	}
	if err != nil {
		return out, err
	}
	defer f.Close()
	if cursor > 0 {
		if _, err := f.Seek(cursor, io.SeekStart); err != nil {
			return out, err
		}
	}

	needle := strings.ToLower(query)
	br := bufio.NewReaderSize(f, 64*1024)
	for len(out.Lines) < limit {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		line, n, err := ws.ReadBoundedLine(br, ws.MaxLogLineBytes)
		if n == 0 && err != nil {
			out.Done = true
			break
		}
		out.NextCursor += n
		if strings.Contains(strings.ToLower(line), needle) {
			out.Lines = append(out.Lines, line)
		}
		if err != nil {
			out.Done = true
			break
		}
	}
	return out, nil
}
