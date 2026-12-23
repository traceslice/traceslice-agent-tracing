//go:build !windows

package agent

import "os/exec"

func runNativeShellCommand(cmdStr string) ([]byte, error) {
	return exec.Command("/bin/sh", "-c", cmdStr).CombinedOutput()
}
