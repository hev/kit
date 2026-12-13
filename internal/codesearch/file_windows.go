package codesearch

import (
	"os"

	"golang.org/x/sys/windows"
)

const readFlags = os.O_RDONLY

func singleLink(f *os.File, _ os.FileInfo) (bool, error) {
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info) != nil || info.NumberOfLinks == 0 {
		return false, ErrScan
	}
	return info.NumberOfLinks == 1 && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0, nil
}
