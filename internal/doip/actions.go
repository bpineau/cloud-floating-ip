package doip

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/digitalocean/godo"
)

func assign(ctx context.Context, api *godo.Client, ip netip.Addr, next int) error {
	// The IPv4 and IPv6 services share these two methods, but use distinct endpoints.
	actions := api.ReservedIPV6Actions
	if ip.Is4() {
		actions = api.ReservedIPActions
	}
	var action *godo.Action
	var err error
	if next == 0 {
		action, _, err = actions.Unassign(ctx, ip.String())
	} else {
		action, _, err = actions.Assign(ctx, ip.String(), next)
	}
	if err != nil {
		return err
	}
	if action == nil || action.ID < 1 {
		return errors.New("missing DigitalOcean action ID. Check status before retrying")
	}
	id := action.ID
	for action.Status == godo.ActionInProgress {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for DigitalOcean action %d: %w", id, ctx.Err())
		case <-time.After(time.Second):
		}
		// IPv6 actions can only be retrieved through the global actions endpoint.
		action, _, err = api.Actions.Get(ctx, id)
		if err != nil {
			return fmt.Errorf("get DigitalOcean action %d: %w", id, err)
		}
		if action == nil || action.ID != id {
			return fmt.Errorf("DigitalOcean returned an unexpected action for %d", id)
		}
	}
	if action.Status != godo.ActionCompleted {
		return fmt.Errorf("DigitalOcean action %d ended with status %q", id, action.Status)
	}
	return nil
}
