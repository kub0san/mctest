//go:build !windows

package hub

// defaultLookup has no portable process-table source; callers see an honest
// "no identity" instead of a guess.
func defaultLookup(int) (ProcessInfo, bool) { return ProcessInfo{}, false }
