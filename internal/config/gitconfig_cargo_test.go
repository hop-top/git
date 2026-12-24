package config

import "testing"

// Cloning build output is opt-in.
func TestCloneCargoTargetDefaultsOff(t *testing.T) {
	if KeyAddCloneCargoTarget != "hop.add.cloneCargoTarget" {
		t.Fatalf("key = %q", KeyAddCloneCargoTarget)
	}
	unset := &GitConfig{RunCmd: func(...string) (string, error) { return "", ErrKeyNotFound }}
	if unset.GetBoolOrDefault(KeyAddCloneCargoTarget) {
		t.Fatal("on by default")
	}
	if Default(KeyAddCloneCargoTarget) != "false" {
		t.Fatalf("default = %q", Default(KeyAddCloneCargoTarget))
	}
}

// Sources other than the one add was created from are a second choice.
func TestCloneCargoTargetSiblingsDefaultsOff(t *testing.T) {
	if KeyAddCloneCargoTargetSiblings != "hop.add.cloneCargoTargetSiblings" {
		t.Fatalf("key = %q", KeyAddCloneCargoTargetSiblings)
	}
	if Default(KeyAddCloneCargoTargetSiblings) != "false" {
		t.Fatalf("default = %q", Default(KeyAddCloneCargoTargetSiblings))
	}
}
