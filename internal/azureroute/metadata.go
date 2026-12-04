package azureroute

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

const metadataURL = "http://169.254.169.254/metadata/instance/compute/resourceId" +
	"?api-version=2021-02-01&format=text"

// LocalInstance reads the VM resource ID directly from Azure IMDS, bypassing proxies.
func LocalInstance(ctx context.Context) (string, error) {
	client := &http.Client{
		Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return instanceID(ctx, client, metadataURL)
}

func instanceID(ctx context.Context, client *http.Client, url string) (string, error) {
	req, err := runtime.NewRequest(ctx, http.MethodGet, url)
	if err != nil {
		return "", err
	}
	req.Raw().Header.Set("Metadata", "true")
	pipeline := runtime.NewPipeline("cloud-floating-ip", "", runtime.PipelineOptions{},
		&policy.ClientOptions{Transport: client, Retry: policy.RetryOptions{
			MaxRetries: 8, MaxRetryDelay: 15 * time.Second,
			StatusCodes: []int{410, 429, 500, 502, 503, 504},
		}})
	res, err := pipeline.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("read Azure IMDS: %s", res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 8192))
	if err != nil {
		return "", err
	}
	raw := strings.TrimSpace(string(body))
	id, err := arm.ParseResourceID(raw)
	if err != nil || !strings.EqualFold(id.ResourceType.Namespace, "Microsoft.Compute") {
		return "", errors.New("invalid compute resource ID from Azure IMDS")
	}
	return raw, nil
}
