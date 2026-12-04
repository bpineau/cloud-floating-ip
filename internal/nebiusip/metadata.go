package nebiusip

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var (
	instanceID = regexp.MustCompile(`^computeinstance-[a-zA-Z0-9][a-zA-Z0-9-]*$`)
	imds       = &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
)

// LocalInstance reads the VM's compute instance ID directly from Nebius IMDS.
func LocalInstance(ctx context.Context) (string, error) {
	return localInstance(ctx, "http://metadata.nebius.internal")
}

func localInstance(ctx context.Context, base string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/v1/instance-data/id", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata", "true")
	resp, err := imds.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("read Nebius IMDS: %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(body))
	if len(body) == 1024 || !instanceID.MatchString(id) {
		return "", errors.New("invalid compute instance ID from Nebius IMDS")
	}
	return id, nil
}
