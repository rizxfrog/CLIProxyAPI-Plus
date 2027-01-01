//go:build !unix && !windows

package magpie

import (
	"errors"
	"os/exec"
)

func startGroup(*exec.Cmd) (func(), error) {
	return nil, errors.New("Bun process groups unsupported on this platform")
}
