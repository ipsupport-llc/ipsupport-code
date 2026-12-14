//go:build !windows

package llm

import "os/exec"

// detachConsole is Windows-only (see keycmd_windows.go).
func detachConsole(*exec.Cmd) {}
