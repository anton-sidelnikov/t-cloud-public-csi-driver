// Package accesskeys provides the AK/SK that sign OBS-style requests (General Purpose SFS
// and OBS): the configured keys or temporary keys issued for the password credentials.
package accesskeys

import (
	"errors"
	"fmt"
	"sync"
	"time"

	golangsdk "github.com/opentelekomcloud/gophertelekomcloud"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/identity/v3/credentials"

	"t-cloud-public-csi-driver/internal/config"
)

const (
	temporaryCredentialsDuration = time.Hour
	temporaryCredentialsRefresh  = 10 * time.Minute
)

// Keys are the AK/SK used to sign requests.
type Keys struct {
	AccessKey     string
	SecretKey     string
	SecurityToken string
	// ExpiresAt is zero for permanent keys.
	ExpiresAt time.Time
}

// Source returns valid keys; temporary keys are renewed before they expire.
type Source interface {
	Keys() (Keys, error)
}

// NewSource uses OS_ACCESS_KEY and OS_SECRET_KEY when they are set. Otherwise it
// authenticates with the OS_* password credentials and issues temporary access keys.
func NewSource(cfg config.Config, authOpts golangsdk.AuthOptions) (Source, error) {
	if !cfg.NeedsCredentials() {
		return noKeys{}, nil
	}
	if cfg.AccessKey != "" {
		return staticKeys{AccessKey: cfg.AccessKey, SecretKey: cfg.SecretKey, SecurityToken: cfg.SecurityToken}, nil
	}
	provider, err := openstack.AuthenticatedClient(authOpts)
	if err != nil {
		return nil, fmt.Errorf("authenticate against T Cloud Public: %w", err)
	}
	identity, err := openstack.NewIdentityV3(provider, golangsdk.EndpointOpts{})
	if err != nil {
		return nil, fmt.Errorf("init IAM client: %w", err)
	}
	return &temporaryKeys{issue: issueTemporaryKeys(provider, identity), now: time.Now}, nil
}

// noKeys is used by node plugins that do not call the API.
type noKeys struct{}

func (noKeys) Keys() (Keys, error) {
	return Keys{}, errors.New("the node plugin has no cloud credentials")
}

// AuthOptions returns the password credentials of the configuration.
func AuthOptions(cfg config.Config) golangsdk.AuthOptions {
	return golangsdk.AuthOptions{
		IdentityEndpoint: cfg.AuthURL,
		Username:         cfg.UserName,
		Password:         cfg.Password,
		DomainName:       cfg.DomainName,
		AllowReauth:      true,
		TenantID:         cfg.ProjectID,
		TenantName:       cfg.ProjectName,
	}
}

type staticKeys Keys

func (k staticKeys) Keys() (Keys, error) {
	return Keys(k), nil
}

// temporaryKeys issues temporary AK/SK with a security token and renews them shortly
// before they expire.
type temporaryKeys struct {
	issue func() (Keys, error)
	now   func() time.Time

	mu     sync.Mutex
	cached Keys
}

func (k *temporaryKeys) Keys() (Keys, error) {
	k.mu.Lock()
	defer k.mu.Unlock()

	if k.cached.AccessKey != "" && k.now().Before(k.cached.ExpiresAt.Add(-temporaryCredentialsRefresh)) {
		return k.cached, nil
	}
	keys, err := k.issue()
	if err != nil {
		return Keys{}, fmt.Errorf("create temporary access keys: %w", err)
	}
	k.cached = keys
	return keys, nil
}

// issueTemporaryKeys creates temporary AK/SK from the token of the provider. The token in
// the request body is not renewed by the SDK, so an expired token is renewed and the call
// is repeated once.
func issueTemporaryKeys(provider *golangsdk.ProviderClient, identity *golangsdk.ServiceClient) func() (Keys, error) {
	create := func() (*credentials.TemporaryCredential, error) {
		return credentials.CreateTemporary(identity, credentials.CreateTemporaryOpts{
			Methods:  []string{"token"},
			Token:    provider.Token(),
			Duration: int(temporaryCredentialsDuration.Seconds()),
		}).Extract()
	}
	return func() (Keys, error) {
		credential, err := create()
		if err != nil && provider.ReauthFunc != nil {
			if reauthErr := provider.ReauthFunc(); reauthErr != nil {
				return Keys{}, fmt.Errorf("%w (re-authentication: %v)", err, reauthErr)
			}
			credential, err = create()
		}
		if err != nil {
			return Keys{}, err
		}
		return temporaryCredential(credential)
	}
}

func temporaryCredential(credential *credentials.TemporaryCredential) (Keys, error) {
	if credential == nil || credential.AccessKey == "" || credential.SecretKey == "" || credential.SecurityToken == "" {
		return Keys{}, fmt.Errorf("IAM returned incomplete temporary access keys")
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, credential.ExpiresAt)
	if err != nil {
		return Keys{}, fmt.Errorf("parse expires_at %q: %w", credential.ExpiresAt, err)
	}
	return Keys{
		AccessKey:     credential.AccessKey,
		SecretKey:     credential.SecretKey,
		SecurityToken: credential.SecurityToken,
		ExpiresAt:     expiresAt,
	}, nil
}
