package magpie

import (
	"os"
	"syscall"
)

const sourceFlags = os.O_RDONLY

// FileInfo.Sys on Windows omits the link count. Query the handle we are
// about to copy, not a second open by name, and reject all reparse tags.
func validPackageEntry(f *os.File, info os.FileInfo) bool {
	var data syscall.ByHandleFileInformation
	return syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &data) == nil &&
		data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT == 0 &&
		(info.IsDir() || data.NumberOfLinks == 1)
}
