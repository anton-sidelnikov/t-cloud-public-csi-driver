package obs

import (
	"context"
	"fmt"
	"net/http"

	"github.com/opentelekomcloud/gophertelekomcloud/openstack/obs"

	backendobs "t-cloud-public-csi-driver/internal/backend/obs"
	"t-cloud-public-csi-driver/internal/config"
)

// Clients creates OBS API clients. The SDK binds the request context to the client, so
// every request gets its own client; they share one HTTP transport.
type Clients struct {
	accessKey, secretKey, securityToken string
	endpoint                            string
	transport                           *http.Transport
}

// NewClients authenticates with OS_ACCESS_KEY, OS_SECRET_KEY and the optional
// OS_SECURITY_TOKEN.
func NewClients(cfg config.Config) (*Clients, error) {
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, fmt.Errorf("OBS requires OS_ACCESS_KEY and OS_SECRET_KEY")
	}
	endpoint := cfg.OBSEndpoint
	if endpoint == "" {
		endpoint = backendobs.Endpoint(cfg.Region)
	}
	return &Clients{
		accessKey:     cfg.AccessKey,
		secretKey:     cfg.SecretKey,
		securityToken: cfg.SecurityToken,
		endpoint:      endpoint,
		transport:     http.DefaultTransport.(*http.Transport).Clone(),
	}, nil
}

// Client returns a client for requests bound to ctx.
func (c *Clients) Client(ctx context.Context) (*obs.ObsClient, error) {
	options := []obs.Configurer{obs.WithHttpTransport(c.transport), obs.WithRequestContext(ctx)}
	if c.securityToken != "" {
		options = append(options, obs.WithSecurityToken(c.securityToken))
	}
	client, err := obs.New(c.accessKey, c.secretKey, c.endpoint, options...)
	if err != nil {
		return nil, fmt.Errorf("init OBS client: %w", err)
	}
	return client, nil
}
