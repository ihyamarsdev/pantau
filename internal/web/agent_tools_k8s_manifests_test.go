package web

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCleanAndAnalyzeExportedWorkloads(t *testing.T) {
	t.Parallel()

	raw := `{
		"items": [
			{
				"apiVersion": "apps/v1",
				"kind": "Deployment",
				"metadata": {
					"name": "api",
					"uid": "1234",
					"resourceVersion": "99",
					"generation": 2,
					"managedFields": [{"manager": "kubectl"}],
					"creationTimestamp": "2026-01-01T00:00:00Z",
					"annotations": {"kubectl.kubernetes.io/last-applied-configuration": "{}"}
				},
				"spec": {
					"template": {
						"spec": {
							"containers": [{"name": "api", "image": "gcr.io/my-proj/api:v1.2.3"}]
						}
					}
				},
				"status": {"availableReplicas": 1}
			},
			{
				"apiVersion": "v1",
				"kind": "Secret",
				"metadata": {"name": "db-creds"},
				"data": {"password": "c3VwZXJzZWNyZXQ="}
			},
			{
				"apiVersion": "v1",
				"kind": "PersistentVolumeClaim",
				"metadata": {"name": "data-pvc"},
				"spec": {"storageClassName": "standard-rwo"}
			},
			{
				"apiVersion": "networking.k8s.io/v1",
				"kind": "Ingress",
				"metadata": {"name": "web-ing", "annotations": {"kubernetes.io/ingress.class": "gce"}}
			},
			{
				"apiVersion": "v1",
				"kind": "ServiceAccount",
				"metadata": {"name": "app-sa", "annotations": {"iam.gke.io/gcp-service-account": "app@proj.iam.gserviceaccount.com"}}
			}
		]
	}`

	res, err := CleanAndAnalyzeExportedWorkloads("gke-prod", "staging", []byte(raw), nil)
	if err != nil {
		t.Fatalf("CleanAndAnalyzeExportedWorkloads: %v", err)
	}

	b, _ := json.Marshal(res)
	s := string(b)

	// Runtime metadata stripped
	for _, forbidden := range []string{"resourceVersion", "managedFields", "creationTimestamp", "last-applied-configuration", "c3VwZXJzZWNyZXQ="} {
		if strings.Contains(s, forbidden) {
			t.Fatalf("expected %q to be stripped/redacted, got: %s", forbidden, s)
		}
	}

	// Secret replaced with {{ vault.SECRET_DB_CREDS_PASSWORD }}
	if !strings.Contains(s, "{{ vault.SECRET_DB_CREDS_PASSWORD }}") {
		t.Fatalf("expected vault placeholder in output: %s", s)
	}
	if len(res.VaultKeysNeeded) != 1 || res.VaultKeysNeeded[0] != "SECRET_DB_CREDS_PASSWORD" {
		t.Fatalf("unexpected VaultKeysNeeded: %+v", res.VaultKeysNeeded)
	}

	// All 4 GKE -> EKS findings detected
	cats := map[string]bool{}
	for _, f := range res.Findings {
		cats[f.Category] = true
	}
	for _, want := range []string{"registry", "storage", "ingress", "iam"} {
		if !cats[want] {
			t.Fatalf("expected finding category %q, got %+v", want, res.Findings)
		}
	}
}
