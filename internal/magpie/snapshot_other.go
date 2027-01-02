//go:build !unix && !windows

package magpie

import "os"

const sourceFlags = os.O_RDONLY

// There is no trusted snapshot implementation on these platforms.
func validPackageEntry(*os.File, os.FileInfo) bool { return false }
