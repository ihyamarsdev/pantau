package cloudinv

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// gcpKeyJSON returns a service account credentials document with a freshly generated RSA key.
func gcpKeyJSON(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	b, err := json.Marshal(map[string]string{"client_email": "pantau@p1.iam.gserviceaccount.com", "private_key": pemKey})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// gcpMock serves the token endpoint and a two-page aggregated instance list. Every list call must carry the token.
func gcpMock(t *testing.T, tokenStatus int) *httptest.Server {
	t.Helper()
	const page1 = `{"items":{
		"zones/us-central1-a":{"instances":[{"id":"111","name":"gce-us","zone":"https://www.googleapis.com/compute/v1/projects/p1/zones/us-central1-a","machineType":"https://www.googleapis.com/compute/v1/projects/p1/zones/us-central1-a/machineTypes/e2-micro","status":"RUNNING","networkInterfaces":[{"networkIP":"10.128.0.2"}]}]},
		"zones/asia-southeast2-a":{"instances":[{"id":"222","name":"gce-jkt-a","zone":"https://www.googleapis.com/compute/v1/projects/p1/zones/asia-southeast2-a","machineType":"https://www.googleapis.com/compute/v1/projects/p1/zones/asia-southeast2-a/machineTypes/e2-medium","status":"RUNNING","labels":{"env":"prod"},"networkInterfaces":[{"networkIP":"10.148.0.5","accessConfigs":[{"natIP":"34.101.1.2"}]}]}]}
	},"nextPageToken":"page-2"}`
	const page2 = `{"items":{"zones/asia-southeast2-b":{"instances":[{"id":"333","name":"gce-jkt-b","zone":"https://www.googleapis.com/compute/v1/projects/p1/zones/asia-southeast2-b","machineType":"https://www.googleapis.com/compute/v1/projects/p1/zones/asia-southeast2-b/machineTypes/e2-small","status":"TERMINATED"}]}}}`
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || r.Form.Get("assertion") == "" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		if tokenStatus != http.StatusOK {
			w.WriteHeader(tokenStatus)
			_, _ = io.WriteString(w, `{"error":"unauthorized_client"}`)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"tok-1","expires_in":3600}`)
	})
	mux.HandleFunc("/compute/v1/projects/p1/aggregated/instances", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-1" {
			http.Error(w, `{"error":{"status":"UNAUTHENTICATED"}}`, http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("pageToken") == "page-2" {
			_, _ = io.WriteString(w, page2)
			return
		}
		_, _ = io.WriteString(w, page1)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func gcpClient(srv *httptest.Server) Client {
	c := DefaultClient(srv.Client())
	c.GCPCompute = srv.URL + "/compute/v1/projects/%s/aggregated/instances"
	c.GCPToken = srv.URL + "/token"
	return c
}

func TestDiscoverGCP(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		region  string // account default region, if any
		wantIDs []string
	}{
		{
			name:    "all zones across both pages, sorted by zone then name",
			wantIDs: []string{"222", "333", "111"},
		},
		{
			name:    "account region filters to asia-southeast2 zones only",
			region:  "asia-southeast2",
			wantIDs: []string{"222", "333"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := gcpMock(t, http.StatusOK)
			fields := map[string]string{"project_id": "p1", "credentials_json": gcpKeyJSON(t), "region": tt.region}
			got, err := gcpClient(srv).Discover(context.Background(), "gcp", fields, "")
			if err != nil {
				t.Fatalf("discover: %v", err)
			}
			var ids []string
			for _, in := range got {
				ids = append(ids, in.InstanceID)
			}
			if !reflect.DeepEqual(ids, tt.wantIDs) {
				t.Fatalf("ids = %v, want %v", ids, tt.wantIDs)
			}
		})
	}
}

func TestDiscoverGCPFieldMapping(t *testing.T) {
	t.Parallel()
	srv := gcpMock(t, http.StatusOK)
	fields := map[string]string{"project_id": "p1", "credentials_json": gcpKeyJSON(t)}
	got, err := gcpClient(srv).Discover(context.Background(), "gcp", fields, "")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	want := Instance{
		Provider: "gcp", InstanceID: "222", Name: "gce-jkt-a", Region: "asia-southeast2", Zone: "asia-southeast2-a",
		Type: "e2-medium", State: "RUNNING", PrivateIP: "10.148.0.5", PublicIP: "34.101.1.2",
		Labels: map[string]string{"env": "prod"},
	}
	for _, in := range got {
		if in.InstanceID == "222" && !reflect.DeepEqual(in, want) {
			t.Fatalf("mapped instance = %+v, want %+v", in, want)
		}
	}
}

func TestDiscoverGCPErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		tokenStatus int
		fields      func(t *testing.T) map[string]string
		wantErr     string
	}{
		{
			name:        "rejected service account reports credentials rejected",
			tokenStatus: http.StatusUnauthorized,
			fields: func(t *testing.T) map[string]string {
				return map[string]string{"project_id": "p1", "credentials_json": gcpKeyJSON(t)}
			},
			wantErr: "credentials rejected",
		},
		{
			name:        "credentials that are not JSON are refused before any call",
			tokenStatus: http.StatusOK,
			fields: func(t *testing.T) map[string]string {
				return map[string]string{"project_id": "p1", "credentials_json": "not-json"}
			},
			wantErr: "credentials_json is not valid JSON",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := gcpMock(t, tt.tokenStatus)
			fields := tt.fields(t)
			_, err := gcpClient(srv).Discover(context.Background(), "gcp", fields, "")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "PRIVATE KEY") {
				t.Fatalf("error leaks key material: %v", err)
			}
		})
	}
}

// ec2Mock answers DescribeInstances in two pages and checks the SigV4 signature shape on every call.
func ec2Mock(t *testing.T, accessKey string, status int) *httptest.Server {
	t.Helper()
	const page1 = `<DescribeInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r1</requestId><nextToken>n2</nextToken><reservationSet><item><reservationId>r-1</reservationId><instancesSet><item>
		<instanceId>i-aaa</instanceId><instanceType>t3.small</instanceType>
		<placement><availabilityZone>ap-southeast-3a</availabilityZone></placement>
		<instanceState><code>16</code><name>running</name></instanceState>
		<privateIpAddress>172.31.1.5</privateIpAddress><ipAddress>13.1.1.5</ipAddress>
		<networkInterfaceSet><item><privateIpAddress>172.31.1.5</privateIpAddress></item></networkInterfaceSet>
		<tagSet><item><key>Name</key><value>web-1</value></item><item><key>env</key><value>prod</value></item></tagSet>
	</item></instancesSet></item></reservationSet></DescribeInstancesResponse>`
	const page2 = `<DescribeInstancesResponse><requestId>r2</requestId><reservationSet><item><reservationId>r-2</reservationId><instancesSet><item>
		<instanceId>i-bbb</instanceId><instanceType>t3.micro</instanceType>
		<placement><availabilityZone>ap-southeast-3b</availabilityZone></placement>
		<instanceState><code>48</code><name>terminated</name></instanceState>
	</item></instancesSet></item></reservationSet></DescribeInstancesResponse>`
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "Action=DescribeInstances") {
			http.Error(w, "wrong action", http.StatusBadRequest)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential="+accessKey+"/") || !strings.Contains(auth, "/ap-southeast-3/ec2/aws4_request") {
			http.Error(w, "bad signature scope", http.StatusForbidden)
			return
		}
		if status != http.StatusOK {
			w.Header().Set("Content-Type", "text/xml")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `<Response><Errors><Error><Code>AuthFailure</Code><Message>AWS access key AKIAEXAMPLE is not valid</Message></Error></Errors></Response>`)
			return
		}
		if strings.Contains(string(body), "NextToken=n2") {
			_, _ = io.WriteString(w, page2)
			return
		}
		_, _ = io.WriteString(w, page1)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func ec2Client(srv *httptest.Server) Client {
	c := DefaultClient(srv.Client())
	c.AWSEC2 = srv.URL + "/%s/"
	return c
}

func TestDiscoverAWS(t *testing.T) {
	t.Parallel()
	const ak = "AKIATESTKEY"
	tests := []struct {
		name    string
		region  string // override passed to Discover
		fields  map[string]string
		wantIDs []string
	}{
		{
			name:    "account region is used and both pages are read",
			fields:  map[string]string{"access_key_id": ak, "secret_access_key": "s3cr3t", "region": "ap-southeast-3"},
			wantIDs: []string{"i-aaa", "i-bbb"},
		},
		{
			name:    "explicit region overrides the account default",
			region:  "ap-southeast-3",
			fields:  map[string]string{"access_key_id": ak, "secret_access_key": "s3cr3t", "region": "us-east-1"},
			wantIDs: []string{"i-aaa", "i-bbb"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := ec2Mock(t, ak, http.StatusOK)
			got, err := ec2Client(srv).Discover(context.Background(), "aws", tt.fields, tt.region)
			if err != nil {
				t.Fatalf("discover: %v", err)
			}
			var ids []string
			for _, in := range got {
				ids = append(ids, in.InstanceID)
			}
			if !reflect.DeepEqual(ids, tt.wantIDs) {
				t.Fatalf("ids = %v, want %v", ids, tt.wantIDs)
			}
		})
	}
}

func TestDiscoverAWSMapping(t *testing.T) {
	t.Parallel()
	srv := ec2Mock(t, "AKIATESTKEY", http.StatusOK)
	fields := map[string]string{"access_key_id": "AKIATESTKEY", "secret_access_key": "s3cr3t", "region": "ap-southeast-3"}
	got, err := ec2Client(srv).Discover(context.Background(), "aws", fields, "")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	want := Instance{
		Provider: "aws", InstanceID: "i-aaa", Name: "web-1", Region: "ap-southeast-3", Zone: "ap-southeast-3a",
		Type: "t3.small", State: "running", PrivateIP: "172.31.1.5", PublicIP: "13.1.1.5",
		Labels: map[string]string{"Name": "web-1", "env": "prod"},
	}
	if len(got) == 0 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("mapped = %+v, want first %+v", got, want)
	}
}

func TestDiscoverAWSErrors(t *testing.T) {
	t.Parallel()
	const secret = "s3cr3t-value"
	tests := []struct {
		name    string
		status  int
		wantErr string
	}{
		{name: "rejected keys report credentials rejected", status: http.StatusForbidden, wantErr: "credentials rejected"},
		{name: "server error reports the status", status: http.StatusInternalServerError, wantErr: "HTTP 500"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := ec2Mock(t, "AKIATESTKEY", tt.status)
			fields := map[string]string{"access_key_id": "AKIATESTKEY", "secret_access_key": secret, "region": "ap-southeast-3"}
			_, err := ec2Client(srv).Discover(context.Background(), "aws", fields, "")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaks the secret access key: %v", err)
			}
		})
	}
}

func TestDiscoverAWSRejectsHostInjection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		region string
	}{
		{name: "dots that would change the host", region: "x.attacker.example"},
		{name: "a path separator", region: "us-east-1/evil"},
		{name: "a query marker", region: "us-east-1?x"},
		{name: "an empty-looking name", region: "not a region"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fields := map[string]string{"access_key_id": "AKIATEST", "secret_access_key": "s3cr3t"}
			_, err := DefaultClient(nil).Discover(context.Background(), "aws", fields, tt.region)
			if err == nil || !strings.Contains(err.Error(), "invalid AWS region") {
				t.Fatalf("err = %v, want invalid AWS region", err)
			}
		})
	}
}

func TestDiscoverUnsupportedProvider(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"azure", "hetzner", "digitalocean", "cloudflare", "kubernetes"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			_, err := DefaultClient(nil).Discover(context.Background(), provider, map[string]string{}, "")
			if err != ErrUnsupported {
				t.Fatalf("err = %v, want ErrUnsupported", err)
			}
		})
	}
}
