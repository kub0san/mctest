//go:build production

package main

import "embed"

// The production build embeds the compiled React bundle from frontend/dist.
//
//go:embed all:frontend/dist
var assets embed.FS
