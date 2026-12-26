package driver

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Alafedoyinsola/virtax-csi/internal/pb/cluster"
	controlmachine "github.com/Alafedoyinsola/virtax-csi/internal/pb/control/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/virtax"
)

// Machines are the machines labelled as this Kubernetes cluster's.
func (c *Controller) Machines(ctx context.Context) ([]*cluster.Placed, error) {
	answer, err := virtax.Again(ctx, func() (*controlmachine.ListAnswer, error) {
		return c.API.Machines.List(ctx, &controlmachine.ListRequest{
			Matching: &machine.Matching{Labels: map[string]string{virtax.LabelCluster: c.Cluster}},
		})
	})
	return answer.GetMachines(), said("listing the machines", err)
}

// Fence unplugs every volume of this driver from a machine, and gives the machine as it is after that.
func (c *Controller) Fence(ctx context.Context, from *cluster.Placed) (*cluster.Placed, error) {
	for name, id := range blocks(from.GetShape()) {
		if name == "boot" {
			continue
		}
		release, ok := c.locks.take(id)
		if !ok {
			return nil, busy(id)
		}
		err := func() error {
			defer release()
			found, err := c.mine(ctx, id, kindVolume)
			if status.Code(err) == codes.FailedPrecondition || err == nil && found == nil {
				return nil // somebody else's disk, or none any more
			}
			if err != nil {
				return err
			}
			return c.unplug(ctx, from, id)
		}()
		if err != nil {
			return nil, err
		}
	}
	return c.node(ctx, from.GetId())
}
