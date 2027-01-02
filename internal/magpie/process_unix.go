//go:build unix

package magpie

import (
	"errors"
	"os/exec"
	"syscall"
)

func startGroup(cmd *exec.Cmd) (func(), error) {
	if !bunPlatformSupported {
		return nil, errors.New("unsupported Bun platform")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			_ = cmd.Process.Kill()
		}
	}, nil
}
