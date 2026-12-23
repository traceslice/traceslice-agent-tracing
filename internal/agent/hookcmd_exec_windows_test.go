//go:build windows

package agent

import (
	"os/exec"
	"syscall"
)

func runNativeShellCommand(cmdStr string) ([]byte, error) {
	cmd := exec.Command("cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: `cmd.exe /d /s /c "` + cmdStr + `"`,
	}
	return cmd.CombinedOutput()
}
