//go:build windows

package llm

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// detachConsole starts the key helper without this process's console, so it
// gets the system code page rather than the caller's. Reported live: a helper
// script that breaks on a UTF-8 console (code page 65001, which several
// terminals use) failed from ipsupport-code and worked when started this way.
// Its stdin is already empty and stderr is still captured, so nothing
// interactive is lost.
func detachConsole(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
}
