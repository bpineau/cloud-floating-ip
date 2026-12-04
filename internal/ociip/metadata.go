package ociip

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/common/auth"
)

var (
	instanceID = regexp.MustCompile(`^ocid1\.instance\.[a-z0-9-]+\.[a-z0-9-]+\.[a-zA-Z0-9.-]+$`)
	imds       = &http.Client{
		Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
)

// LocalInstance reads the instance OCID from OCI IMDSv2 without using a proxy.
func LocalInstance(ctx context.Context) (string, error) {
	base := os.Getenv("OCI_METADATA_BASE_URL")
	if base == "" {
		base = "http://169.254.169.254/opc/v2"
	}
	url := strings.TrimRight(base, "/") + "/instance/id"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer Oracle")
	res, err := imds.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("read OCI IMDS: %s", res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1024))
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(body))
	if len(body) == 1024 || !instanceID.MatchString(id) {
		return "", errors.New("invalid instance OCID from OCI IMDS")
	}
	return id, nil
}

type authDispatcher struct {
	ctx   context.Context
	https common.HTTPRequestDispatcher
}

func (d authDispatcher) Do(r *http.Request) (*http.Response, error) {
	r = r.WithContext(d.ctx)
	if r.URL.Scheme == "http" {
		return imds.Do(r)
	}
	return d.https.Do(r)
}

func connect(ctx context.Context, region string, local bool) (clients, error) {
	if !local {
		return newClients(common.DefaultConfigProvider(), region)
	}
	// The SDK retries instance-principal discovery without accepting a context.
	type result struct {
		api clients
		err error
	}
	done := make(chan result, 1)
	go func() {
		cfg, err := auth.InstancePrincipalConfigurationProviderWithCustomClient(
			func(d common.HTTPRequestDispatcher) (common.HTTPRequestDispatcher, error) {
				return authDispatcher{ctx, d}, nil
			})
		var api clients
		if err == nil && ctx.Err() == nil {
			api, err = newClients(cfg, region)
		}
		done <- result{api, err}
	}()
	select {
	case <-ctx.Done():
		return clients{}, ctx.Err()
	case r := <-done:
		if err := ctx.Err(); err != nil {
			return clients{}, err
		}
		return r.api, r.err
	}
}
