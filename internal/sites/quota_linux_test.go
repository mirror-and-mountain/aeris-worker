//go:build linux

package sites

import (
	"errors"
	"testing"
)

func TestQuotaProjectSelectionSkipsExistingAndReservedIDs(t *testing.T) {
	inspect := func(id uint32) (bool, error) { return id == 10, nil }
	id, err := unusedProjectID(10, 12, map[uint32]bool{11: true}, inspect)
	if err != nil || id != 12 {
		t.Fatalf("unexpected project ID: %d %v", id, err)
	}
	if _, err := unusedProjectID(10, 11, map[uint32]bool{11: true}, inspect); err == nil {
		t.Fatal("exhausted project ID range was accepted")
	}
	uncertain := errors.New("cannot inspect quota")
	if _, err := unusedProjectID(10, 11, nil, func(uint32) (bool, error) { return false, uncertain }); !errors.Is(err, uncertain) {
		t.Fatalf("uncertain project ownership was accepted: %v", err)
	}
}
