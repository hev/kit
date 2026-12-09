package usage

import (
	"os"
	"time"
)

func fileTime(path string) (time.Time, error) {
	s, e := os.Stat(path)
	if e != nil {
		return time.Time{}, e
	}
	return s.ModTime(), nil
}
