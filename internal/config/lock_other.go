//go:build !windows

package config

// lockFile is a no-op outside Windows: mctest is Windows-first and the
// concurrent-patch guarantee is only claimed there.
func lockFile(path string) (func(), error) {
	return func() {}, nil
}
