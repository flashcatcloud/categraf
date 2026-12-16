package huatuo

import (
	"context"
	"testing"

	"flashcat.cloud/categraf/inputs"
)

// The agent drops the input: a managed instance must stop its process loop.
func TestInputDropStopsManagedInstance(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	inputs.MayDrop(&Huatuo{Instances: []*Instance{{cancelFunc: cancel}, {}}})
	if ctx.Err() == nil {
		t.Fatal("managed huatuo process loop still running")
	}
}
