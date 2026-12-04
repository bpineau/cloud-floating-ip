package gceroute

import (
	"context"
	"fmt"
	"net/http"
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
	// Early versions sent a bare IPv4 address as the destination.
	cidr := old.DestRange
	if !strings.Contains(cidr, "/") {
		cidr += "/32"
	}
	switch {
	case resourcePath(old.Network) != resourcePath(r.body.Network):
		return fmt.Errorf("route %s belongs to network %s", r.body.Name, old.Network)
	case cidr != r.body.DestRange:
		return fmt.Errorf("route %s has destination %s", r.body.Name, old.DestRange)
	case old.RouteType != "" && old.RouteType != "STATIC", len(old.Tags) != 0,
		old.NextHopIp == "" && old.NextHopInstance == "":
		return fmt.Errorf("route %s is not an untagged static VM route", r.body.Name)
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
			return fmt.Errorf("unnamed operation with status %q", op.Status)
		}
		wait := r.svc.GlobalOperations.Wait(r.project, op.Name)
		next, err := submit(ctx, wait.Context(ctx).Do)
		if err != nil {
			return fmt.Errorf("wait for operation %s: %w", op.Name, err)
		}
		op = next
		// A best-effort wait may return immediately, even while still pending.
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

// Mutations carry a stable request ID so a retry can recover the original operation.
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
