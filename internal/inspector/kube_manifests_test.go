package inspector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pantau/internal/store"
)

func TestValidateKubeInputs(t *testing.T) {
	t.Parallel()

	idCases := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "valid", input: "my-release-1", wantErr: false},
		{name: "empty", input: "", wantErr: true},
		{name: "leading dash", input: "-f", wantErr: true},
		{name: "traversal", input: "a/../b", wantErr: true},
		{name: "semicolon", input: "foo;rm -rf", wantErr: true},
		{name: "pipe", input: "foo|bar", wantErr: true},
		{name: "dollar", input: "foo$(id)", wantErr: true},
	}
	for _, tc := range idCases {
		t.Run("id/"+tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateKubeIdentifier(tc.input, "release")
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateKubeIdentifier(%q) err=%v, wantErr=%v", tc.input, err, tc.wantErr)
			}
		})
	}

	pathCases := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "valid nested", input: "overlays/eks/kustomization.yaml", wantErr: false},
		{name: "empty", input: "", wantErr: true},
		{name: "absolute", input: "/etc/passwd", wantErr: true},
		{name: "traversal", input: "../../secret.yaml", wantErr: true},
		{name: "leading dash", input: "-rf.yaml", wantErr: true},
	}
	for _, tc := range pathCases {
		t.Run("path/"+tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateManifestRelPath(tc.input)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateManifestRelPath(%q) err=%v, wantErr=%v", tc.input, err, tc.wantErr)
			}
		})
	}
}

func TestKubeManifestEngine_RenderDryRunApply(t *testing.T) {
	t.Parallel()

	var recordedDirs []string
	fakeRunner := func(ctx context.Context, bin string, args []string) (string, string, int, error) {
		for _, a := range args {
			if strings.Contains(a, "pantau-k8s-") {
				recordedDirs = append(recordedDirs, a)
			}
		}
		if strings.HasSuffix(bin, "helm") {
			if len(args) > 0 && args[0] == "history" {
				return `[{"revision":1,"status":"superseded","chart":"nginx-1.0.0"}]`, "", 0, nil
			}
			return "apiVersion: v1\nkind: Service\nmetadata:\n  name: demo\npassword=supersecret\n", "", 0, nil
		}
		// kubectl
		if len(args) > 0 && args[0] == "kustomize" {
			return "apiVersion: apps/v1\nkind: Deployment\n", "", 0, nil
		}
		for _, a := range args {
			if a == "diff" {
				return "--- a/deploy\n+++ b/deploy\n", "", 1, errors.New("exit status 1")
			}
		}
		return "apiVersion: apps/v1\nkind: Deployment\n", "", 0, nil
	}

	eng := &KubeManifestEngine{
		Run:        fakeRunner,
		KubectlBin: "/usr/bin/kubectl",
		HelmBin:    "/usr/bin/helm",
	}

	clusterFull := &store.KubeCluster{
		ID:         1,
		Name:       "eks-prod",
		Provider:   "eks",
		KubeMode:   "full",
		Kubeconfig: "apiVersion: v1\nkind: Config\n",
	}
	clusterRO := &store.KubeCluster{
		ID:         2,
		Name:       "gke-ro",
		Provider:   "gke",
		KubeMode:   "read-only",
		Kubeconfig: "apiVersion: v1\nkind: Config\n",
	}

	cases := []struct {
		name     string
		manifest *store.KubeManifest
	}{
		{
			name: "raw",
			manifest: &store.KubeManifest{
				ID:               1,
				Name:             "raw-app",
				Engine:           store.KubeManifestEngineRaw,
				SourceType:       store.KubeManifestSourceInline,
				Files:            map[string]string{"01-secret.yaml": "password={{ vault.DB_PASS }}\n"},
				DefaultNamespace: "staging",
			},
		},
		{
			name: "kustomize",
			manifest: &store.KubeManifest{
				ID:               2,
				Name:             "kust-app",
				Engine:           store.KubeManifestEngineKustomize,
				SourceType:       store.KubeManifestSourceInline,
				Files:            map[string]string{"kustomization.yaml": "resources:\n- deploy.yaml\n", "deploy.yaml": "kind: Deployment\n"},
				DefaultNamespace: "staging",
			},
		},
		{
			name: "helm",
			manifest: &store.KubeManifest{
				ID:               3,
				Name:             "helm-app",
				Engine:           store.KubeManifestEngineHelm,
				SourceType:       store.KubeManifestSourceInline,
				HelmReleaseName:  "my-release",
				HelmChart:        "oci://ghcr.io/org/chart",
				Files:            map[string]string{"values.yaml": "token: {{ vault.DB_PASS }}\n"},
				DefaultNamespace: "staging",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := KubeManifestExecRequest{
				Manifest:     tc.manifest,
				Cluster:      clusterFull,
				Namespace:    "staging",
				VaultSecrets: map[string]string{"DB_PASS": "s3cr3t-value"},
			}

			// Render (allowed even on read-only)
			roReq := req
			roReq.Cluster = clusterRO
			rRes, err := eng.Render(context.Background(), roReq)
			if err != nil {
				t.Fatalf("Render failed: %v", err)
			}
			if strings.Contains(rRes.RenderedYAML, "s3cr3t-value") {
				t.Fatalf("secret leaked in RenderedYAML: %s", rRes.RenderedYAML)
			}

			// DryRun
			dRes, err := eng.DryRun(context.Background(), req)
			if err != nil {
				t.Fatalf("DryRun failed: %v", err)
			}
			if dRes.Status != "success" {
				t.Fatalf("DryRun status = %s", dRes.Status)
			}

			// Apply on full cluster
			aRes, err := eng.Apply(context.Background(), req)
			if err != nil {
				t.Fatalf("Apply failed: %v", err)
			}
			if aRes.Status != "success" {
				t.Fatalf("Apply status = %s", aRes.Status)
			}

			// Apply on read-only cluster MUST be rejected
			if _, err := eng.Apply(context.Background(), roReq); !errors.Is(err, ErrKubeReadOnly) {
				t.Fatalf("expected ErrKubeReadOnly, got %v", err)
			}
		})
	}

	// Verify temp 0700 workspaces were cleaned up
	for _, d := range recordedDirs {
		base := d
		if filepath.Ext(d) != "" {
			base = filepath.Dir(d)
		}
		if _, err := os.Stat(base); !os.IsNotExist(err) {
			t.Fatalf("expected temp workspace %s to be removed", base)
		}
	}
}
