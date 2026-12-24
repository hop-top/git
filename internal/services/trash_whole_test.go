package services

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
)

// A folder on another volume is neither copied nor moved.
func TestMoveWhole_OtherVolume(t *testing.T) {
	data, folder := t.TempDir(), filepath.Join(t.TempDir(), "x")
	t.Setenv("GIT_HOP_DATA_HOME", filepath.Join(data, "not", "there", "yet"))
	if err := os.MkdirAll(filepath.Join(folder, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	defer func(f func(string) (uint64, bool)) { deviceOf = f }(deviceOf)
	deviceOf = func(path string) (uint64, bool) {
		if path == data {
			return 1, true
		}
		return 2, path == folder
	}
	trash := NewTrash(afero.NewOsFs())
	if _, _, err := trash.MoveWhole(folder); err == nil {
		t.Error("moved")
	}
	if left, err := os.ReadDir(data); err != nil || len(left) > 0 {
		t.Errorf("made %v, %v", left, err)
	}
	if _, err := os.Stat(filepath.Join(folder, "d")); err != nil {
		t.Error(err)
	}
}
