package networkguard

import (
	"context"
	"os"
	"testing"
)

func TestApplyReplacesExistingPolicy(t *testing.T) {
	if os.Getenv("AERIS_TEST_NETWORKGUARD_APPLY") != "1" {
		t.Skip("set AERIS_TEST_NETWORKGUARD_APPLY=1 only on a disposable Linux VM")
	}
	if os.Geteuid() != 0 {
		t.Fatal("network policy integration requires root")
	}
	uplink := os.Getenv("AERIS_TEST_NETWORKGUARD_UPLINK")
	if uplink == "" {
		t.Fatal("set AERIS_TEST_NETWORKGUARD_UPLINK to a public egress interface")
	}
	ctx := context.Background()
	exists, err := tableExists(ctx, "aeris_isolation")
	if err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("refusing to overwrite an existing Aeris isolation policy")
	}
	t.Cleanup(func() {
		if err := Remove(context.Background()); err != nil {
			t.Errorf("remove disposable network policy: %v", err)
		}
	})
	config := Config{Uplinks: []string{uplink}}
	if err := Apply(ctx, config); err != nil {
		t.Fatalf("install network policy: %v", err)
	}
	if err := Apply(ctx, config); err != nil {
		t.Fatalf("replace existing network policy: %v", err)
	}
	exists, err = tableExists(ctx, "aeris_isolation")
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatal("network policy table is missing after replacement")
	}
}
