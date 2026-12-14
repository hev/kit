//go:build !linux && !darwin && !windows

package dispatch

func readHostBootID() string { return "" }
