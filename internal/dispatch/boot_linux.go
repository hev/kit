//go:build linux

package dispatch

import (
	"os"
	"strings"
)

func readHostBootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(b))
	if id == "" || strings.Trim(id, "0-") == "" {
		return ""
	}
	return id
}
