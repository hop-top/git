package services

// SetCargoDeviceForTest replaces how the volume of a path is told, so a
// second volume needs no second filesystem. It returns the restore.
func SetCargoDeviceForTest(fn func(path string) (uint64, bool)) func() {
	prev := deviceOf
	deviceOf = fn
	return func() { deviceOf = prev }
}
