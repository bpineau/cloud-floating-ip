package doip

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var metadataClient = &http.Client{
	Timeout:       2 * time.Second,
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: stopRedirect,
}

func stopRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// LocalInstance reads the Droplet ID from link-local metadata with no proxy or redirects.
func LocalInstance(ctx context.Context) (string, error) {
	return localInstance(ctx, "http://169.254.169.254")
}

func localInstance(ctx context.Context, base string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/metadata/v1/id", nil)
	if err != nil {
		return "", err
	}
	resp, err := metadataClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("read DigitalOcean metadata: %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(body))
	if _, err := parseID(id); len(body) == 64 || err != nil {
		return "", errors.New("invalid Droplet ID from DigitalOcean metadata")
	}
	return id, nil
}

func parseID(s string) (int, error) {
	id, err := strconv.Atoi(s)
	if err != nil || id < 1 || strconv.Itoa(id) != s {
		return 0, errors.New("invalid Droplet ID")
	}
	return id, nil
}
