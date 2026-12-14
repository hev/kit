//go:build darwin

package dispatch

import (
	"strings"

	"golang.org/x/sys/unix"
)

func readHostBootID() string {
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return ""
	}
	boot = strings.TrimSpace(boot)
	if boot == "" || strings.Trim(boot, "0-") == "" {
		return ""
	}
	return boot
}
