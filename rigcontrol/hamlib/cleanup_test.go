//go:build cgo && libhamlib && !windows

package hamlib

import "testing"

func TestDummyRigClose(t *testing.T) {
	rig, err := OpenSerial(RigModel(1), "/dev/null", 9600)
	if err != nil {
		t.Fatalf("open dummy rig: %v", err)
	}
	if err := rig.Close(); err != nil {
		t.Fatalf("close dummy rig: %v", err)
	}
	if err := rig.Close(); err != nil {
		t.Fatalf("close dummy rig twice: %v", err)
	}
}
