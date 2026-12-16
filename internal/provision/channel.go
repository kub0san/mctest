package provision

import (
	"fmt"
	"strconv"
	"strings"
)

// Build is one downloadable Fill v3 build.
type Build struct {
	ID      int    `json:"id"`
	Channel string `json:"channel"`
	Name    string
	URL     string
	SHA256  string
	Size    int64
}

// SelectBuild applies the channel policy. want is "latest", "latest-stable"
// or an exact build id. The default (latest-stable) never silently picks an
// alpha: if no stable build exists it falls back to the newest build and
// returns a warning the caller must surface.
func SelectBuild(builds []Build, want string) (Build, string, error) {
	if len(builds) == 0 {
		return Build{}, "", fmt.Errorf("PROVISIONING_FAILED: no builds available")
	}
	warnFor := func(b Build) string {
		if b.Channel != "STABLE" {
			return fmt.Sprintf("no STABLE build selected: using %s build %d", b.Channel, b.ID)
		}
		return ""
	}
	switch want {
	case "", "latest-stable":
		for _, b := range builds { // newest first
			if b.Channel == "STABLE" {
				return b, "", nil
			}
		}
		return builds[0], warnFor(builds[0]), nil
	case "latest":
		return builds[0], warnFor(builds[0]), nil
	default:
		id, err := strconv.Atoi(want)
		if err != nil {
			return Build{}, "", fmt.Errorf("INVALID_REQUEST: unknown build selector %q", want)
		}
		for _, b := range builds {
			if b.ID == id {
				return b, warnFor(b), nil
			}
		}
		return Build{}, "", fmt.Errorf("PROVISIONING_FAILED: build %d not found", id)
	}
}

// ChannelLabel is the display form for a channel (UI shows it everywhere).
func ChannelLabel(channel string) string {
	return strings.ToUpper(channel)
}
