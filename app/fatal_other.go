//go:build !windows

package main

import "fmt"

// showFatalDialog prints the error; non-Windows desktop builds keep a console.
func showFatalDialog(title, message string) {
	fmt.Printf("%s: %s\n", title, message)
}
