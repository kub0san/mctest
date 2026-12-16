//go:build !production

package main

import (
	"io/fs"
	"os"
)

// Outside production builds (tests, `wails3 dev`) the frontend is served by
// Vite, and the dist directory may not exist yet - so never embed it here.
var assets fs.FS = os.DirFS("frontend/dist")
