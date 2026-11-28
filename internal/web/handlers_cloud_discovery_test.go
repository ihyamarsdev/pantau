package web

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"pantau/internal/cloudinv"
	"pantau/internal/store"
)

// ec2VMMock answers DescribeInstances with two VMs (one running, one terminated) and counts the calls.
func ec2VMMock(t *testing.T, calls *atomic.Int64) *httptest.Server {
	t.Helper()
	const body = `<DescribeInstancesResponse><reservationSet><item><instancesSet>
		<item><instanceId>i-aaa</instanceId><instanceType>t3.small</instanceType><placement><availabilityZone>ap-southeast-3a</availabilityZone></placement>
			<instanceState><name>running</name></instanceState><privateIpAddress>172.31.1.5</privateIpAddress><ipAddress>13.1.1.5</ipAddress>
			<tagSet><item><key>Name</key><value>web-1</value></item></tagSet></item>
		<item><instanceId>i-bbb</instanceId><instanceType>t3.micro</instanceType><placement><availabilityZone>ap-southeast-3b</availabilityZone></placement>
			<instanceState><name>terminated</name></instanceState></item>
	</instancesSet></item></reservationSet></DescribeInstancesResponse>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKIATEST/") {
			http.Error(w, "unsigned", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// seedAWSAccount stores an AWS Cloud Account and points the server's VM client at the mock.
func seedAWSAccount(t *testing.T, srv *Server, db *store.DB, mockURL string) int64 {
	t.Helper()
	id, err := db.CreateTFCloudAccount(&store.TFCloudAccount{Name: "aws-prod", Provider: "aws", Fields: map[string]string{
		"access_key_id": "AKIATEST", "secret_access_key": "s3cr3t", "region": "ap-southeast-3",
	}})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}
	c := cloudinv.DefaultClient(nil)
	c.AWSEC2 = mockURL + "/%s/"
	srv.cloudVMClient = &c
	return id
}

func decodeCloudResp(t *testing.T, rec *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return m
}

func findVM(t *testing.T, m map[string]interface{}, instanceID string) map[string]interface{} {
	t.Helper()
	for _, v := range m["vms"].([]interface{}) {
		vm := v.(map[string]interface{})
		if vm["instance_id"] == instanceID {
			return vm
		}
	}
	t.Fatalf("vm %s not in %v", instanceID, m["vms"])
	return nil
}

func TestCloudDiscoverFlagsRegisteredVMs(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	var calls atomic.Int64
	mock := ec2VMMock(t, &calls)
	acct := seedAWSAccount(t, srv, db, mock.URL)

	tests := []struct {
		name       string
		registerID string // a Host to create before the list, pointing at this instance ID
		wantStatus map[string]string
	}{
		{
			name:       "nothing registered: both VMs are unregistered",
			wantStatus: map[string]string{"i-aaa": "unregistered", "i-bbb": "unregistered"},
		},
		{
			name:       "a host with the same provider and instance ID is registered",
			registerID: "i-aaa",
			wantStatus: map[string]string{"i-aaa": "registered", "i-bbb": "unregistered"},
		},
	}
	for _, tt := range tests {
		// Not parallel: the subtests share one database and the cache is per server.
		t.Run(tt.name, func(t *testing.T) {
			if tt.registerID != "" {
				hid, err := db.CreateHost(&store.Host{Name: "web-1", Host: "13.1.1.5", Port: 22, User: "root",
					Provider: "aws", CloudAccountID: acct, InstanceID: tt.registerID})
				if err != nil {
					t.Fatal(err)
				}
				defer db.DeleteHost(hid)
			}
			srv.cloudVMs = cloudVMCache{} // every subtest reads the provider afresh
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/cloud-accounts/"+itoa(acct)+"/discover-hosts?refresh=true", nil)
			srv.handleCloudAccountDiscovery(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			m := decodeCloudResp(t, rec)
			for id, want := range tt.wantStatus {
				if got := findVM(t, m, id)["status"]; got != want {
					t.Fatalf("%s status = %v, want %v", id, got, want)
				}
			}
		})
	}
}

func TestCloudDiscoverCacheAndRefresh(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	var calls atomic.Int64
	acct := seedAWSAccount(t, srv, db, ec2VMMock(t, &calls).URL)
	srv.cloudVMs = cloudVMCache{}

	tests := []struct {
		name       string
		query      string
		wantCached bool
		wantCalls  int64 // total provider calls after this request
	}{
		{name: "first request reads the provider", query: "", wantCached: false, wantCalls: 1},
		{name: "second request inside the TTL is served from cache", query: "", wantCached: true, wantCalls: 1},
		{name: "refresh=true bypasses the cache", query: "?refresh=true", wantCached: false, wantCalls: 2},
	}
	for _, tt := range tests {
		// Not parallel: the calls counter and the cache are shared across the sequence.
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/cloud-accounts/"+itoa(acct)+"/discover-hosts"+tt.query, nil)
			srv.handleCloudAccountDiscovery(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			if got := decodeCloudResp(t, rec)["cached"]; got != tt.wantCached {
				t.Fatalf("cached = %v, want %v", got, tt.wantCached)
			}
			if got := calls.Load(); got != tt.wantCalls {
				t.Fatalf("provider calls = %d, want %d", got, tt.wantCalls)
			}
		})
	}
}

func TestCloudImport(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	var calls atomic.Int64
	acct := seedAWSAccount(t, srv, db, ec2VMMock(t, &calls).URL)

	post := func(t *testing.T, body string) (*httptest.ResponseRecorder, map[string]interface{}) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/cloud-accounts/"+itoa(acct)+"/import-hosts", bytes.NewBufferString(body))
		srv.handleCloudAccountDiscovery(rec, req)
		if rec.Code == http.StatusOK {
			return rec, decodeCloudResp(t, rec)
		}
		return rec, nil
	}
	hostCount := func(t *testing.T) int {
		t.Helper()
		n, err := db.CountHosts()
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("dry run previews without saving", func(t *testing.T) {
		before := hostCount(t)
		_, m := post(t, `{"instance_ids":["i-aaa"],"dry_run":true,"environment":"dr"}`)
		if m == nil || m["dry_run"] != true {
			t.Fatalf("dry run response: %v", m)
		}
		if got := m["results"].([]interface{})[0].(map[string]interface{})["status"]; got != "would_import" {
			t.Fatalf("status = %v, want would_import", got)
		}
		if hostCount(t) != before {
			t.Fatal("dry run must not create hosts")
		}
	})

	t.Run("import saves a host with the location and the public address", func(t *testing.T) {
		_, m := post(t, `{"instance_ids":["i-aaa"],"environment":"dr"}`)
		if m == nil || m["imported"] != float64(1) {
			t.Fatalf("import response: %v", m)
		}
		hostID := int64(m["results"].([]interface{})[0].(map[string]interface{})["host_id"].(float64))
		h, err := db.GetHost(hostID)
		if err != nil || h == nil {
			t.Fatalf("saved host: %v %v", h, err)
		}
		if h.Provider != "aws" || h.InstanceID != "i-aaa" || h.CloudAccountID != acct || h.Environment != "dr" ||
			h.Region != "ap-southeast-3" || h.Host != "13.1.1.5" || h.Name != "web-1" || h.User != "root" || h.Port != 22 {
			t.Fatalf("saved host = %+v", h)
		}
	})

	t.Run("importing the same VM again is skipped", func(t *testing.T) {
		_, m := post(t, `{"instance_ids":["i-aaa"]}`)
		res := m["results"].([]interface{})[0].(map[string]interface{})
		if res["status"] != "skipped" || m["imported"] != float64(0) {
			t.Fatalf("second import = %v", m)
		}
	})

	t.Run("an unknown instance is reported, not failed", func(t *testing.T) {
		_, m := post(t, `{"instance_ids":["i-missing"],"dry_run":true}`)
		if got := m["results"].([]interface{})[0].(map[string]interface{})["status"]; got != "not_found" {
			t.Fatalf("status = %v, want not_found", got)
		}
	})

	t.Run("a terminated VM with no address is an error row", func(t *testing.T) {
		_, m := post(t, `{"instance_ids":["i-bbb"],"dry_run":true}`)
		res := m["results"].([]interface{})[0].(map[string]interface{})
		if res["status"] != "error" || res["reason"] == nil {
			t.Fatalf("status = %v, want error with reason", res)
		}
	})

	badRequests := []struct {
		name string
		body string
	}{
		{name: "empty instance list", body: `{"instance_ids":[]}`},
		{name: "unknown address kind", body: `{"instance_ids":["i-aaa"],"address":"vpn"}`},
		{name: "negative key id", body: `{"instance_ids":["i-aaa"],"key_id":-1}`},
		{name: "unknown SSH key", body: `{"instance_ids":["i-aaa"],"key_id":999}`},
		{name: "not JSON", body: `{`},
	}
	for _, tt := range badRequests {
		t.Run("refused: "+tt.name, func(t *testing.T) {
			rec, _ := post(t, tt.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestCloudAccountRouteErrors(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	var calls atomic.Int64
	acct := seedAWSAccount(t, srv, db, ec2VMMock(t, &calls).URL)
	azure, err := db.CreateTFCloudAccount(&store.TFCloudAccount{Name: "azure", Provider: "azure", Fields: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{name: "unknown account", method: http.MethodGet, path: "/api/cloud-accounts/999/discover-hosts", want: http.StatusNotFound},
		{name: "non-numeric id", method: http.MethodGet, path: "/api/cloud-accounts/abc/discover-hosts", want: http.StatusBadRequest},
		{name: "wrong method on discover", method: http.MethodPost, path: "/api/cloud-accounts/" + itoa(acct) + "/discover-hosts", want: http.StatusMethodNotAllowed},
		{name: "unknown action", method: http.MethodGet, path: "/api/cloud-accounts/" + itoa(acct) + "/delete-everything", want: http.StatusNotFound},
		{name: "provider without a driver is refused", method: http.MethodGet, path: "/api/cloud-accounts/" + itoa(azure) + "/discover-hosts", want: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.handleCloudAccountDiscovery(rec, httptest.NewRequest(tt.method, tt.path, nil))
			if rec.Code != tt.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, tt.want, rec.Body.String())
			}
		})
	}
}

func TestMatchCloudVMs(t *testing.T) {
	t.Parallel()
	vms := []cloudinv.Instance{
		{Provider: "gcp", InstanceID: "111", Name: "a", PrivateIP: "10.0.0.5"},
		{Provider: "aws", InstanceID: "i-1", Name: "b", PublicIP: "13.1.1.1", PrivateIP: "172.31.0.9"},
		{Provider: "aws", InstanceID: "i-2", Name: "c", PrivateIP: "172.31.0.10"},
	}
	tests := []struct {
		name  string
		hosts []store.Host
		want  map[string]string // instance ID -> status
	}{
		{
			name:  "no hosts",
			hosts: nil,
			want:  map[string]string{"111": "unregistered", "i-1": "unregistered", "i-2": "unregistered"},
		},
		{
			name:  "match by provider and instance ID",
			hosts: []store.Host{{ID: 1, Provider: "aws", InstanceID: "i-2"}},
			want:  map[string]string{"111": "unregistered", "i-1": "unregistered", "i-2": "registered"},
		},
		{
			name:  "match by public IP regardless of provider",
			hosts: []store.Host{{ID: 2, Provider: "on-prem", Host: "13.1.1.1"}},
			want:  map[string]string{"111": "unregistered", "i-1": "registered", "i-2": "unregistered"},
		},
		{
			name:  "a private IP of another provider does not match",
			hosts: []store.Host{{ID: 3, Provider: "on-prem", Host: "10.0.0.5"}},
			want:  map[string]string{"111": "unregistered", "i-1": "unregistered", "i-2": "unregistered"},
		},
		{
			name:  "a private IP matches within its own provider",
			hosts: []store.Host{{ID: 4, Provider: "gcp", Host: "10.0.0.5"}},
			want:  map[string]string{"111": "registered", "i-1": "unregistered", "i-2": "unregistered"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := map[string]string{}
			for _, d := range matchCloudVMs(vms, tt.hosts) {
				got[d.InstanceID] = d.Status
			}
			for id, want := range tt.want {
				if got[id] != want {
					t.Fatalf("%s = %s, want %s (all: %v)", id, got[id], want, got)
				}
			}
		})
	}
}

// gcpVMMock serves a GCP token endpoint and one aggregated VM list: a RUNNING VM in asia-southeast2-a with a public IP.
func gcpVMMock(t *testing.T) *httptest.Server {
	t.Helper()
	const list = `{"items":{"zones/asia-southeast2-a":{"instances":[{"id":"777","name":"gce-jkt","zone":"https://x/projects/p1/zones/asia-southeast2-a","machineType":"https://x/machineTypes/e2-medium","status":"RUNNING","networkInterfaces":[{"networkIP":"10.148.0.7","accessConfigs":[{"natIP":"34.101.9.9"}]}]}]}}}`
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil || r.Form.Get("assertion") == "" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"tok-web"}`)
	})
	mux.HandleFunc("/compute/v1/projects/p1/aggregated/instances", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-web" {
			http.Error(w, `{"error":{"status":"UNAUTHENTICATED"}}`, http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, list)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// The GCP path end to end through the handlers: list, dry-run import, then a real import that keeps the location.
func TestCloudDiscoverGCPThroughHandlers(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	creds, _ := json.Marshal(map[string]string{"client_email": "pantau@p1.iam.gserviceaccount.com",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	acct, err := db.CreateTFCloudAccount(&store.TFCloudAccount{Name: "gcp-prod", Provider: "gcp",
		Fields: map[string]string{"project_id": "p1", "credentials_json": string(creds), "region": "asia-southeast2"}})
	if err != nil {
		t.Fatal(err)
	}
	mock := gcpVMMock(t)
	c := cloudinv.DefaultClient(nil)
	c.GCPCompute = mock.URL + "/compute/v1/projects/%s/aggregated/instances"
	c.GCPToken = mock.URL + "/token"
	srv.cloudVMClient = &c
	srv.cloudVMs = cloudVMCache{}

	rec := httptest.NewRecorder()
	srv.handleCloudAccountDiscovery(rec, httptest.NewRequest(http.MethodGet, "/api/cloud-accounts/"+itoa(acct)+"/discover-hosts?refresh=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("discover: %d %s", rec.Code, rec.Body.String())
	}
	vm := findVM(t, decodeCloudResp(t, rec), "777")
	if vm["status"] != "unregistered" || vm["region"] != "asia-southeast2" || vm["zone"] != "asia-southeast2-a" {
		t.Fatalf("gcp vm = %v", vm)
	}

	post := func(body string) map[string]interface{} {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.handleCloudAccountDiscovery(rec, httptest.NewRequest(http.MethodPost, "/api/cloud-accounts/"+itoa(acct)+"/import-hosts", bytes.NewBufferString(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("import: %d %s", rec.Code, rec.Body.String())
		}
		return decodeCloudResp(t, rec)
	}
	if m := post(`{"instance_ids":["777"],"dry_run":true}`); m["results"].([]interface{})[0].(map[string]interface{})["status"] != "would_import" {
		t.Fatalf("dry run = %v", m)
	}
	post(`{"instance_ids":["777"],"address":"public","environment":"prod"}`)
	hosts, _ := db.ListHosts()
	var got *store.Host
	for i := range hosts {
		if hosts[i].InstanceID == "777" {
			got = &hosts[i]
		}
	}
	if got == nil || got.Provider != "gcp" || got.Region != "asia-southeast2" || got.CloudAccountID != acct ||
		got.Host != "34.101.9.9" || got.Environment != "prod" {
		t.Fatalf("saved gcp host = %+v", got)
	}
}
