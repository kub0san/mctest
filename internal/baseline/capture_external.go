package baseline

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"time"

	"mctest/internal/daemon/auth"
	"mctest/internal/fsutil"
)

// CaptureExternalStopped captures a baseline from an old, non-mctest server
// folder during migration. It is migration-only: it needs no instance row and
// never fabricates one. It refuses a folder whose server is still running (a
// session lock or a listening server port) and verifies every copied hash.
func (b *Baselines) CaptureExternalStopped(ctx context.Context, root string, profile CaptureProfile) (BaselineID, error) {
	serverRoot, err := fsutil.CanonicalPath(root)
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(serverRoot); err != nil {
		return "", err
	} else if !fi.IsDir() {
		return "", auth.Coded("INVALID_REQUEST", "%s is not a server directory", root)
	}
	if err := checkServerStopped(serverRoot); err != nil {
		return "", err
	}
	if profile.Owner == "" {
		profile.Owner = "migration"
	}
	bl, err := b.capture(ctx, captureRequest{
		owner:      profile.Owner,
		kind:       KindBaseline,
		serverRoot: serverRoot,
		profile:    profile,
	})
	if err != nil {
		return "", err
	}
	return bl.ID, nil
}

// checkServerStopped is the fail-closed liveness check for a folder mctest
// does not supervise: no world session lock and no listener on server-port.
func checkServerStopped(serverRoot string) error {
	worlds, err := resolveWorldDirs(serverRoot)
	if err != nil {
		return err
	}
	for _, dir := range append(worlds, serverRoot) {
		if _, err := os.Stat(filepath.Join(dir, "session.lock")); err == nil {
			return auth.Coded("SERVER_RUNNING", "session.lock exists in %s: stop the server first", dir)
		}
	}
	port := "25565"
	if props, err := readProperties(filepath.Join(serverRoot, "server.properties")); err == nil {
		if v := props["server-port"]; v != "" {
			port = v
		}
	}
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 300*time.Millisecond)
	if err == nil {
		conn.Close()
		return auth.Coded("SERVER_RUNNING", "a server is listening on port %s: stop it first", port)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return auth.Coded("INVALID_REQUEST", "server-port %q is not usable: %v", port, err)
	}
	return nil
}
