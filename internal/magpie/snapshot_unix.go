//go:build unix

package magpie

import (
	"os"
	"syscall"
)

// A FIFO substituted after Lstat must not block the bridge during reload.
const sourceFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOFOLLOW

func validPackageEntry(_ *os.File, info os.FileInfo) bool {
	return info.IsDir() || info.Sys().(*syscall.Stat_t).Nlink == 1
}
