package obs

import (
	"context"
	"fmt"
	"net/http"

	golangsdk "github.com/opentelekomcloud/gophertelekomcloud"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/obs"

	backendobs "t-cloud-public-csi-driver/internal/backend/obs"
	"t-cloud-public-csi-driver/internal/cloud/accesskeys"
	"t-cloud-public-csi-driver/internal/config"
)

// Clients creates OBS API clients. The SDK binds the request context to the client, so
// every request gets its own client; they share one HTTP transport.
type Clients struct {
	keys      accesskeys.Source
	endpoint  string
	transport *http.Transport
}

// NewClients authenticates with OS_ACCESS_KEY and OS_SECRET_KEY when they are set, and
// with temporary access keys issued for the OS_* password credentials otherwise.
func NewClients(cfg config.Config, authOpts golangsdk.AuthOptions) (*Clients, error) {
	keys, err := accesskeys.NewSource(cfg, authOpts)
	if err != nil {
		return nil, err
	}
	endpoint := cfg.OBSEndpoint
	if endpoint == "" {
		endpoint = backendobs.Endpoint(cfg.Region)
	}
	return &Clients{
		keys:      keys,
		endpoint:  endpoint,
		transport: http.DefaultTransport.(*http.Transport).Clone(),
	}, nil
}

// Client returns a client for requests bound to ctx.
func (c *Clients) Client(ctx context.Context) (*obs.ObsClient, error) {
	keys, err := c.keys.Keys()
	if err != nil {
		return nil, err
	}
	options := []obs.Configurer{obs.WithHttpTransport(c.transport), obs.WithRequestContext(ctx)}
	if keys.SecurityToken != "" {
		options = append(options, obs.WithSecurityToken(keys.SecurityToken))
	}
	client, err := obs.New(keys.AccessKey, keys.SecretKey, c.endpoint, options...)
	if err != nil {
		return nil, fmt.Errorf("init OBS client: %w", err)
	}
	return client, nil
}
