//go:build arppacket

package arp_packet

import (
	"errors"
	"testing"

	"flashcat.cloud/categraf/types"
)

// Only a missing device means an empty instance. A broken device must fail
// Init, so that a reload keeps the running instance instead of dropping it.
func TestInitErrors(t *testing.T) {
	if err := (&Instance{}).Init(); !errors.Is(err, types.ErrInstancesEmpty) {
		t.Fatalf("no device: %v", err)
	}
	err := (&Instance{Ethdevice: "categraf-no-such-if0"}).Init()
	if err == nil || errors.Is(err, types.ErrInstancesEmpty) {
		t.Fatalf("missing device: %v", err)
	}
}
