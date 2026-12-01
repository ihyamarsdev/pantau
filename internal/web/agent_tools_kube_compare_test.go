package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pantau/internal/store"
)

func TestKubeCompareDiffSubset(t *testing.T) {
	t.Parallel()
	repo, err := parseYAMLObjects(`
apiVersion: apps/v1
kind: Deployment
metadata: {name: api, labels: {app: api}}
spec:
  replicas: 2
  template:
    spec:
      containers:
      - name: api
        image: reg/api:staging-3724a05
        ports: [{containerPort: 5000}]
        resources: {limits: {cpu: "1000m", memory: 4G}}
        env: [{name: MODE, value: "staging"}, {name: EMPTY, value: ""}]
---
apiVersion: v1
kind: Service
metadata: {name: model-server-service, namespace: apps}
spec: {ports: [{port: 8001}]}
`, "apps")
	if err != nil || len(repo) != 2 {
		t.Fatalf("parse: %v, %d objects", err, len(repo))
	}
	if repo[0].Namespace != "apps" || repo[0].key() != "Deployment/apps/api" {
		t.Fatalf("default namespace not applied: %+v", repo[0])
	}

	live, err := parseLiveList(`{"items":[
	 {"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api","namespace":"apps","labels":{"app":"api","extra":"x"}},
	  "spec":{"replicas":2,"progressDeadlineSeconds":600,"template":{"spec":{"containers":[
	   {"name":"istio-proxy","image":"istio"},
	   {"name":"api","image":"reg/api:staging-4b0f418","ports":[{"containerPort":5000,"protocol":"TCP"}],
	    "resources":{"limits":{"cpu":"1","memory":"4G"}},"env":[{"name":"MODE","value":"staging"},{"name":"EMPTY"}]}]}}},
	  "status":{"readyReplicas":0}},
	 {"kind":"ReplicaSet","metadata":{"name":"api-1","namespace":"apps","ownerReferences":[{"kind":"Deployment"}]}}
	]}`)
	if err != nil || len(live) != 1 {
		t.Fatalf("live parse: %v, %d objects (owned objects must be skipped)", err, len(live))
	}

	var diffs []compareDiff
	diffSubset(repo[0].body, live[0].body, "", &diffs)
	if len(diffs) != 1 {
		t.Fatalf("want only the image diff, got %+v", diffs)
	}
	d := diffs[0]
	if d.Path != ".spec.template.spec.containers[api].image" || d.Repo != "reg/api:staging-3724a05" || d.Live != "reg/api:staging-4b0f418" {
		t.Fatalf("unexpected diff %+v", d)
	}

	diffs = nil
	diffSubset(repo[1].body, nil, "", &diffs)
	if len(diffs) == 0 {
		t.Fatal("an object absent from live must produce diffs")
	}
}

func TestKubeCompareQuantity(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		a, b string
		eq   bool
	}{{"1000m", "1", true}, {"0.5", "500m", true}, {"1Gi", "1024Mi", true}, {"4G", "4Gi", false}, {"100m", "1", false}} {
		if got := scalarEqual(c.a, c.b, ".x.resources.limits.cpu"); got != c.eq {
			t.Errorf("%s vs %s: got %v want %v", c.a, c.b, got, c.eq)
		}
	}
	if scalarEqual("1000m", "1", ".spec.replicas") {
		t.Error("quantities must only be normalised under resources")
	}
}

func TestKubeCompareKustomizeDirs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, p := range []string{"a/kustomization.yaml", "b/kustomization.yml", "b/nested/kustomization.yaml", "c/deploy.yaml", ".git/kustomization.yaml"} {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dirs, err := kustomizeDirs(root)
	if err != nil {
		t.Fatal(err)
	}
	var rel []string
	for _, d := range dirs {
		r, _ := filepath.Rel(root, d)
		rel = append(rel, filepath.ToSlash(r))
	}
	if got := strings.Join(rel, ","); got != "a,b,b/nested" {
		t.Fatalf("dirs = %s", got)
	}
	if dirs, _ := kustomizeDirs(filepath.Join(root, "a")); len(dirs) != 1 {
		t.Fatalf("a folder with its own kustomization renders alone, got %v", dirs)
	}
}

func TestBuildManifestExecRequestUsesAbsoluteRepoDir(t *testing.T) {
	t.Parallel()
	srv, db, cleanup := setupTestServer(t)
	defer cleanup()
	srv.SetReposDir(t.TempDir()) // a non-empty root, so joining it onto the absolute Dir would show
	dir := t.TempDir()
	repoID, err := db.CreateGitRepo(&store.GitRepo{Name: "infra", URL: "https://h.example/o/infra.git", Branch: "main", Dir: dir, Auth: "none"})
	if err != nil {
		t.Fatal(err)
	}
	m := &store.KubeManifest{SourceType: store.KubeManifestSourceGit, GitRepoID: repoID}
	req, _, err := srv.buildManifestExecRequest(m, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if req.GitRepoDir != dir {
		t.Fatalf("GitRepoDir = %q, want the clone path %q", req.GitRepoDir, dir)
	}
}
