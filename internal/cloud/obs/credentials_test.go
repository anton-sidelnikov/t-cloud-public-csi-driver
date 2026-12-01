package obs

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"t-cloud-public-csi-driver/internal/cloud/accesskeys"
)

func TestWriteCredentialProcess(t *testing.T) {
	expires := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	if err := writeCredentialProcess(&out, accesskeys.Keys{AccessKey: "ak", SecretKey: "sk", SecurityToken: "token", ExpiresAt: expires}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"Version": 1.0, "AccessKeyId": "ak", "SecretAccessKey": "sk", "SessionToken": "token", "Expiration": "2026-11-30T11:50:00Z"}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("%s = %v, want %v (output %s)", key, got[key], value, out.String())
		}
	}

	out.Reset()
	if err := writeCredentialProcess(&out, accesskeys.Keys{AccessKey: "ak", SecretKey: "sk"}); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out.Bytes(), []byte("Expiration")) || bytes.Contains(out.Bytes(), []byte("SessionToken")) {
		t.Fatalf("permanent keys output %s", out.String())
	}
}
