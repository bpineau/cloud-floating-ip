package aliroute

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const metadataURL = "http://100.100.100.200/latest"

// LocalInstance reads the ECS instance and region IDs using an IMDSv2 session token.
func LocalInstance(ctx context.Context) (string, string, error) {
	client := &http.Client{Timeout: 2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	return identity(ctx, client, metadataURL)
}

func identity(ctx context.Context, client *http.Client, base string) (string, string, error) {
	read := func(method, path, header, val string) (string, error) {
		req, err := http.NewRequestWithContext(ctx, method, base+path, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set(header, val)
		res, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			return "", fmt.Errorf("ECS metadata %s: %s", path, res.Status)
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 4097))
		if err != nil {
			return "", err
		}
		s := strings.TrimSpace(string(body))
		if s == "" || len(body) > 4096 {
			return "", errors.New("invalid ECS metadata response")
		}
		return s, nil
	}
	const header = "X-aliyun-ecs-metadata-token"
	token, err := read(http.MethodPut, "/api/token", header+"-ttl-seconds", "60")
	if err != nil {
		return "", "", err
	}
	id, err := read(http.MethodGet, "/meta-data/instance-id", header, token)
	if err != nil {
		return "", "", err
	}
	region, err := read(http.MethodGet, "/meta-data/region-id", header, token)
	if err != nil {
		return "", "", err
	}
	if !instanceID.MatchString(id) || !regionID.MatchString(region) {
		return "", "", errors.New("invalid ECS identity from metadata")
	}
	return id, region, nil
}
