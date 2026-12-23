package fsutil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// DirSize is the on-disk footprint of one tree: the summed sizes of its
// regular files. A missing tree is zero, not an error.
func DirSize(dir string) (int64, error) {
	if dir == "" {
		return 0, nil
	}
	var total int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		total += fi.Size()
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	return total, err
}

// DataRootDirs lists the data-root subtrees that disk_budget_gb bounds. It is
// the ONE data set that create admission and baseline retention both account
// against (design R14: instance, baseline and cache data, including staging
// and cache growth):
//   - instances: provisioned server trees, running or stopped;
//   - baselines: READY baselines plus capture/restore .staging;
//   - artifacts: the content-addressed baseline cache and its trash;
//   - cache: downloaded server jars, plugins, custom jars and Java runtimes;
//   - backups: verified SQLite backups.
//
// The live database, credentials and logs are not prunable data and do not
// count.
func DataRootDirs(dataRoot string) []string {
	return []string{
		filepath.Join(dataRoot, "instances"),
		filepath.Join(dataRoot, "baselines"),
		filepath.Join(dataRoot, "artifacts"),
		filepath.Join(dataRoot, "cache"),
		filepath.Join(dataRoot, "backups"),
	}
}

// DataRootUsage is the actual on-disk footprint of DataRootDirs. An empty
// data root is zero: callers without one have nothing to measure.
func DataRootUsage(dataRoot string) (int64, error) {
	if dataRoot == "" {
		return 0, nil
	}
	var total int64
	for _, dir := range DataRootDirs(dataRoot) {
		n, err := DirSize(dir)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}
