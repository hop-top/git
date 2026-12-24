package services

// statDevice cannot tell on Windows, where nothing is cloned anyway.
func statDevice(string) (uint64, bool) { return 0, false }
