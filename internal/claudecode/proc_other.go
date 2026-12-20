//go:build !unix

package claudecode

import "os/exec"

// ownProcessGroup has no equivalent on this platform.
func ownProcessGroup(*exec.Cmd) {}

// killProcessGroup kills the process itself; its children cannot be reached.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
