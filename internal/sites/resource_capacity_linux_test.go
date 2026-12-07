//go:build linux

package sites

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCgroupCapacityUsesInheritedLimits(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "init"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"cpu.max": "400000 100000", "memory.max": "4294967296"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cpu, memory, err := constrainCgroupV2(root, "/init", 10000, 16000)
	if err != nil || cpu != 4000 || memory != 4096 {
		t.Fatalf("inherited capacity = %d, %d, %v", cpu, memory, err)
	}
	if err := os.Remove(filepath.Join(root, "memory.max")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := constrainCgroupV2(root, "/init", 10000, 16000); err == nil {
		t.Fatal("missing memory controller was accepted")
	}
}
