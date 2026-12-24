package services

// SetCargoDeviceForTest replaces how the volume of a path is told, so a
// second volume needs no second filesystem. It returns the restore.
func SetCargoDeviceForTest(fn func(path string) (uint64, bool)) func() {
	prev := deviceOf
	deviceOf = fn
	return func() { deviceOf = prev }
}

// SetBorrowForTest replaces how a build lock is borrowed, as on a
// filesystem that answers otherwise, and returns a function that restores
// it.
func SetBorrowForTest(borrow func(string) (func(), bool, error)) func() {
	prev := borrowLock
	borrowLock = borrow
	return func() { borrowLock = prev }
}
