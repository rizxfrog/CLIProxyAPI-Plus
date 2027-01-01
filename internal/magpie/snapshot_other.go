//go:build !unix

package magpie

import "os"

const sourceFlags = os.O_RDONLY

func regularSource(info os.FileInfo) bool {
	return info.Mode().IsRegular()
}
