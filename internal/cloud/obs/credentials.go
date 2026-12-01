package obs

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"t-cloud-public-csi-driver/internal/cloud/accesskeys"
	"t-cloud-public-csi-driver/internal/config"
)

// credentialsRefresh makes the FUSE client renew temporary keys before they expire.
const credentialsRefresh = 10 * time.Minute

// credentialProcessOutput is the output of an AWS credential_process.
type credentialProcessOutput struct {
	Version         int
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string
	SessionToken    string     `json:",omitempty"`
	Expiration      *time.Time `json:",omitempty"`
}

// WriteCredentials writes the access keys of the configuration from the environment as an
// AWS credential_process. The FUSE client of password-authenticated volumes runs it and
// runs it again when the reported expiration has passed.
func WriteCredentials(w io.Writer) error {
	if os.Getenv("CSI_BACKEND") == "" {
		if err := os.Setenv("CSI_BACKEND", config.BackendOBS); err != nil {
			return err
		}
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	source, err := accesskeys.NewSource(cfg, accesskeys.AuthOptions(cfg))
	if err != nil {
		return err
	}
	keys, err := source.Keys()
	if err != nil {
		return err
	}
	return writeCredentialProcess(w, keys)
}

func writeCredentialProcess(w io.Writer, keys accesskeys.Keys) error {
	out := credentialProcessOutput{
		Version:         1,
		AccessKeyID:     keys.AccessKey,
		SecretAccessKey: keys.SecretKey,
		SessionToken:    keys.SecurityToken,
	}
	if !keys.ExpiresAt.IsZero() {
		expiration := keys.ExpiresAt.Add(-credentialsRefresh).UTC()
		out.Expiration = &expiration
	}
	if err := json.NewEncoder(w).Encode(out); err != nil {
		return fmt.Errorf("write credentials: %w", err)
	}
	return nil
}
