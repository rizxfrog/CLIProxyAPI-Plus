//go:build unix

package magpie

import (
	"os"
	"syscall"
)

// A FIFO substituted after Lstat must not block the bridge during reload.
const sourceFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOFOLLOW

func regularSource(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1
}
