package provision

import "path/filepath"

// CachePath is the content-addressed location of a downloaded artifact:
// cache\jars\<sha256>.jar. GC must never delete an entry still referenced by
// a baseline, instance or rollback record (see the artifact_refs authority).
func CachePath(dir, sha256 string) string {
	return filepath.Join(dir, sha256+".jar")
}
