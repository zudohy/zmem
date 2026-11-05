//go:build !windows

package cli

import (
	"os/exec"
	"syscall"
)

// detachProcess starts the daemon in a new session so it survives the
// launching terminal and is not signalled with the caller's process group.
func detachProcess(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
