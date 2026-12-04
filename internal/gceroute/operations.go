package gceroute

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"strings"

	"github.com/google/uuid"
	"github.com/googleapis/gax-go/v2"
	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

type staticRoute struct {
	svc     *compute.Service
	project string
	body    *compute.Route
}

func (r staticRoute) checkExisting(old *compute.Route) error {
	// Older routes may store the destination address without a /32 suffix.
	cidr, err := netip.ParsePrefix(old.DestRange)
	if err != nil {
		if ip, err := netip.ParseAddr(old.DestRange); err == nil && ip.Is4() {
			cidr = netip.PrefixFrom(ip, 32)
		}
	}
	switch {
	case resourcePath(old.Network) != resourcePath(r.body.Network):
		return fmt.Errorf("route %s belongs to network %s", r.body.Name, old.Network)
	case cidr.String() != r.body.DestRange:
		return fmt.Errorf("route %s has destination %s, expected %s",
			r.body.Name, old.DestRange, r.body.DestRange)
	case old.RouteType != "" && old.RouteType != "STATIC", len(old.Tags) != 0,
		old.NextHopIp == "" && old.NextHopInstance == "":
		return fmt.Errorf("expected %s to be an untagged static route to a VM", r.body.Name)
	}
	return nil
}

func (r staticRoute) insert(ctx context.Context) error {
	insert := r.svc.Routes.Insert(r.project, r.body).RequestId(uuid.NewString())
	op, err := submit(ctx, insert.Context(ctx).Do)
	if err != nil {
		return err
	}
	return r.wait(ctx, op)
}

func (r staticRoute) remove(ctx context.Context) error {
	del := r.svc.Routes.Delete(r.project, r.body.Name).RequestId(uuid.NewString())
	op, err := submit(ctx, del.Context(ctx).Do)
	if err != nil {
		return err
	}
	return r.wait(ctx, op)
}

func (r staticRoute) wait(ctx context.Context, op *compute.Operation) error {
	var backoff gax.Backoff
	for op.Status != "DONE" {
		if op.Name == "" {
			return fmt.Errorf("unnamed Compute Engine operation (status %q)",
				op.Status)
		}
		wait := r.svc.GlobalOperations.Wait(r.project, op.Name)
		next, err := submit(ctx, wait.Context(ctx).Do)
		if err != nil {
			return fmt.Errorf("wait for operation %s: %w", op.Name, err)
		}
		op = next
		// Compute Engine can return from Wait before the operation finishes.
		if op.Status != "DONE" {
			if err := gax.Sleep(ctx, backoff.Pause()); err != nil {
				return err
			}
		}
	}
	if op.Error != nil || op.HttpErrorStatusCode != 0 {
		details := []string{op.HttpErrorMessage}
		if op.Error != nil {
			for _, e := range op.Error.Errors {
				details = append(details, e.Code+": "+e.Message)
			}
		}
		return fmt.Errorf("operation %s failed: %s", op.Name,
			strings.TrimSpace(strings.Join(details, " ")))
	}
	return nil
}

// Each create or delete request keeps its ID across retries to avoid applying it twice.
func submit(
	ctx context.Context, call func(...googleapi.CallOption) (*compute.Operation, error),
) (*compute.Operation, error) {
	retry := gax.OnHTTPCodes(gax.Backoff{},
		http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout)
	for {
		op, err := call()
		if err == nil {
			return op, nil
		}
		delay, ok := retry.Retry(err)
		if !ok {
			return nil, err
		}
		if err := gax.Sleep(ctx, delay); err != nil {
			return nil, err
		}
	}
}
