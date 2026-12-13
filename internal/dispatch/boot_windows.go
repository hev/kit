//go:build windows

package dispatch

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func readHostBootID() string {
	var boot struct {
		ID       windows.GUID
		Firmware uint32
		Padding  uint32
		Flags    uint64
	}
	var size uint32
	if err := windows.NtQuerySystemInformation(windows.SystemBootEnvironmentInformation, unsafe.Pointer(&boot), uint32(unsafe.Sizeof(boot)), &size); err != nil {
		return ""
	}
	if size < 16 || boot.ID == (windows.GUID{}) {
		return ""
	}
	return boot.ID.String()
}
