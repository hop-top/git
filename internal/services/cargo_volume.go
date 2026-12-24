package services

// deviceOf tells the volume of a path. Tests replace it.
var deviceOf = statDevice

// otherVolume reports whether a and b are known to be on different
// volumes: a clone cannot cross one, nor a rename.
func otherVolume(a, b string) bool {
	da, aok := deviceOf(a)
	db, bok := deviceOf(b)
	return aok && bok && da != db
}
