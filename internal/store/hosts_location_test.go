package store_test

import (
	"encoding/json"
	"testing"

	"pantau/internal/store"
)

// A Host's location must survive create, update and a System Snapshot round trip; "on-prem" is the default.
func TestNormalizeLocation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   store.Host
		want store.Host
	}{
		{
			name: "empty provider defaults to on-prem",
			in:   store.Host{},
			want: store.Host{Provider: "on-prem"},
		},
		{
			name: "whitespace-only provider defaults to on-prem",
			in:   store.Host{Provider: "   "},
			want: store.Host{Provider: "on-prem"},
		},
		{
			name: "provider and environment are lowercased, free text trimmed",
			in:   store.Host{Provider: " AWS ", Environment: " Prod ", Region: " ap-southeast-3 ", InstanceID: " i-0abc "},
			want: store.Host{Provider: "aws", Environment: "prod", Region: "ap-southeast-3", InstanceID: "i-0abc"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := tt.in
			h.NormalizeLocation()
			if h.Provider != tt.want.Provider || h.Environment != tt.want.Environment ||
				h.Region != tt.want.Region || h.InstanceID != tt.want.InstanceID {
				t.Fatalf("got %+v, want %+v", h, tt.want)
			}
		})
	}
}

func TestHostLocation_CreateUpdateRoundTrip(t *testing.T) {
	t.Parallel()
	db, cleanup := setupTestDB(t)
	defer cleanup()
	acct := mustCloudAccount(t, db, "gcp-prod")

	tests := []struct {
		name string
		in   store.Host
		want store.Host
	}{
		{
			name: "on-prem host keeps the default and no account",
			in:   store.Host{Name: "rack-1", Host: "10.0.0.5", Port: 22, User: "root"},
			want: store.Host{Provider: "on-prem"},
		},
		{
			name: "cloud host keeps account link, region, instance and environment",
			in: store.Host{Name: "gce-1", Host: "34.1.1.1", Port: 22, User: "root",
				Provider: "gcp", Region: "asia-southeast2", CloudAccountID: acct.ID, InstanceID: "4711", Environment: "prod"},
			want: store.Host{Provider: "gcp", Region: "asia-southeast2", CloudAccountID: acct.ID, InstanceID: "4711", Environment: "prod"},
		},
	}
	for _, tt := range tests {
		// Not parallel: the subtests share one database handle.
		t.Run(tt.name, func(t *testing.T) {
			h := tt.in
			id, err := db.CreateHost(&h)
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			got, err := db.GetHost(id)
			if err != nil || got == nil {
				t.Fatalf("get: %v %v", got, err)
			}
			assertLocation(t, got, tt.want)

			// An update to another provider is stored as given, and listing returns the same location.
			got.Provider, got.Region, got.CloudAccountID = "other", "dc-jakarta", 0
			if err := db.UpdateHost(got); err != nil {
				t.Fatalf("update: %v", err)
			}
			again, _ := db.GetHost(id)
			assertLocation(t, again, store.Host{Provider: "other", Region: "dc-jakarta", InstanceID: tt.want.InstanceID, Environment: tt.want.Environment})
			list, _ := db.ListHosts()
			for _, l := range list {
				if l.ID == id {
					assertLocation(t, &l, store.Host{Provider: "other", Region: "dc-jakarta", InstanceID: tt.want.InstanceID, Environment: tt.want.Environment})
				}
			}
		})
	}
}

func TestHostLocation_SnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	db1, cleanup1 := setupTestDB(t)
	defer cleanup1()
	acct := mustCloudAccount(t, db1, "aws-dr")
	id, err := db1.CreateHost(&store.Host{Name: "ec2-dr", Host: "13.1.1.1", Port: 22, User: "ec2-user",
		Provider: "aws", Region: "ap-southeast-3", CloudAccountID: acct.ID, InstanceID: "i-0abc123", Environment: "dr"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := db1.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var decoded store.SnapshotPayload
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}

	db2, cleanup2 := setupTestDB(t)
	defer cleanup2()
	if err := db2.ImportSnapshot(&decoded); err != nil {
		t.Fatalf("import: %v", err)
	}
	got, _ := db2.GetHost(id)
	if got == nil {
		t.Fatal("restored host missing")
	}
	assertLocation(t, got, store.Host{Provider: "aws", Region: "ap-southeast-3", CloudAccountID: acct.ID, InstanceID: "i-0abc123", Environment: "dr"})
}

// Snapshots written before the location columns carry no provider; they must restore as on-prem, not as ”.
func TestHostLocation_RestoreSnapshotWithoutLocation(t *testing.T) {
	t.Parallel()
	db1, cleanup1 := setupTestDB(t)
	defer cleanup1()
	id, err := db1.CreateHost(&store.Host{Name: "legacy", Host: "10.0.0.9", Port: 22, User: "root"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := db1.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	for i := range payload.Hosts {
		payload.Hosts[i].Provider = ""
		payload.Hosts[i].Region, payload.Hosts[i].InstanceID, payload.Hosts[i].Environment = "", "", ""
		payload.Hosts[i].CloudAccountID = 0
	}

	db2, cleanup2 := setupTestDB(t)
	defer cleanup2()
	if err := db2.ImportSnapshot(payload); err != nil {
		t.Fatalf("import: %v", err)
	}
	got, _ := db2.GetHost(id)
	if got == nil {
		t.Fatal("restored host missing")
	}
	assertLocation(t, got, store.Host{Provider: "on-prem"})
}

// assertLocation compares only the location fields, so unrelated Host columns do not affect these tests.
func assertLocation(t *testing.T, h *store.Host, want store.Host) {
	t.Helper()
	if h.Provider != want.Provider || h.Region != want.Region || h.CloudAccountID != want.CloudAccountID ||
		h.InstanceID != want.InstanceID || h.Environment != want.Environment {
		t.Fatalf("location = {provider:%q region:%q account:%d instance:%q env:%q}, want {provider:%q region:%q account:%d instance:%q env:%q}",
			h.Provider, h.Region, h.CloudAccountID, h.InstanceID, h.Environment,
			want.Provider, want.Region, want.CloudAccountID, want.InstanceID, want.Environment)
	}
}
