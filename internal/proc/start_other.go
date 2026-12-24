//go:build !linux && !darwin

package proc

func startTime(int) (string, bool) { return "", false }
