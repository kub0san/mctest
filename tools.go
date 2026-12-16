//go:build tools

// Package tools pins build-time tool dependencies so `go mod tidy` keeps them.
package tools

import (
	_ "github.com/modelcontextprotocol/go-sdk/mcp"
	_ "github.com/wailsapp/wails/v3/pkg/application"
)
