package web

import (
	"strings"
	"testing"

	"pantau/internal/store"
)

// validHostLocation accepts the defaults and linked accounts of the same provider, and refuses every other combination.
func TestValidHostLocation(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()

	awsID, err := db.CreateTFCloudAccount(&store.TFCloudAccount{Name: "aws-prod", Provider: "aws", Fields: map[string]string{}})
	if err != nil {
		t.Fatalf("create aws account: %v", err)
	}

	tests := []struct {
		name    string
		h       store.Host
		wantErr string // substring of the expected error; empty means accepted
	}{
		{name: "default on-prem host", h: store.Host{Provider: "on-prem"}},
		{name: "cloud host linked to an account of its provider", h: store.Host{Provider: "aws", CloudAccountID: awsID, Region: "ap-southeast-3", Environment: "prod"}},
		{name: "environment slug with a dash", h: store.Host{Provider: "on-prem", Environment: "uat-2"}},
		{name: "unknown provider is refused", h: store.Host{Provider: "azurex"}, wantErr: "invalid provider"},
		{name: "provider outside the enum is refused", h: store.Host{Provider: "cloudflare"}, wantErr: "invalid provider"},
		{name: "environment with symbols is refused", h: store.Host{Provider: "on-prem", Environment: "prod!"}, wantErr: "invalid environment"},
		{name: "region longer than 64 characters is refused", h: store.Host{Provider: "on-prem", Region: strings.Repeat("r", 65)}, wantErr: "region must be at most 64"},
		{name: "negative account id is refused", h: store.Host{Provider: "aws", CloudAccountID: -1}, wantErr: "invalid cloud_account_id"},
		{name: "missing account is refused", h: store.Host{Provider: "aws", CloudAccountID: 999}, wantErr: "cloud account 999 not found"},
		{name: "account of another provider is refused", h: store.Host{Provider: "gcp", CloudAccountID: awsID}, wantErr: "is aws, but the host provider is gcp"},
		{name: "on-prem host cannot link a cloud account", h: store.Host{Provider: "on-prem", CloudAccountID: awsID}, wantErr: "is aws, but the host provider is on-prem"},
	}
	for _, tt := range tests {
		// Not parallel: parallel subtests would outlive the deferred cleanup that closes the database.
		t.Run(tt.name, func(t *testing.T) {
			h := tt.h
			h.NormalizeLocation() // the handlers normalize before validating, so the test does too
			err := srv.validHostLocation(&h)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("want accepted, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}
