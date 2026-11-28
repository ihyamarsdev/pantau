package store

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestKubeManifestCRUDAndSnapshotRoundTrip(t *testing.T) {
	t.Parallel()

	srcPath := filepath.Join(t.TempDir(), "src.db")
	src, err := Open(srcPath)
	if err != nil {
		t.Fatalf("open src db: %v", err)
	}
	t.Cleanup(func() { _ = src.Close() })

	m := &KubeManifest{
		Name:             "web-app",
		Description:      "sample raw manifest",
		Engine:           KubeManifestEngineRaw,
		SourceType:       KubeManifestSourceInline,
		Files:            map[string]string{"deploy.yaml": "apiVersion: apps/v1\nkind: Deployment\n"},
		DefaultNamespace: "staging",
	}
	id, err := src.CreateKubeManifest(m)
	if err != nil {
		t.Fatalf("CreateKubeManifest: %v", err)
	}
	if id <= 0 {
		t.Fatalf("expected positive id, got %d", id)
	}

	// Duplicate name should fail with ErrKubeManifestNameTaken
	if _, err := src.CreateKubeManifest(&KubeManifest{Name: "WEB-APP", Engine: KubeManifestEngineRaw}); err != ErrKubeManifestNameTaken {
		t.Fatalf("expected ErrKubeManifestNameTaken, got %v", err)
	}

	got, err := src.GetKubeManifest(id)
	if err != nil {
		t.Fatalf("GetKubeManifest: %v", err)
	}
	if got.Files["deploy.yaml"] == "" || got.DefaultNamespace != "staging" {
		t.Fatalf("unexpected manifest: %+v", got)
	}

	// Update
	got.Description = "updated"
	got.Engine = KubeManifestEngineKustomize
	if err := src.UpdateKubeManifest(got); err != nil {
		t.Fatalf("UpdateKubeManifest: %v", err)
	}

	// Rolling pruning: insert 55 runs, expect 50 kept
	for i := 1; i <= 55; i++ {
		_, err := src.CreateKubeManifestRun(&KubeManifestRun{
			ManifestID: id,
			Namespace:  "staging",
			Action:     "render",
			Status:     "success",
			LogOutput:  fmt.Sprintf("run-%d", i),
		})
		if err != nil {
			t.Fatalf("CreateKubeManifestRun %d: %v", i, err)
		}
	}
	runs, err := src.ListKubeManifestRuns(id, 50)
	if err != nil {
		t.Fatalf("ListKubeManifestRuns: %v", err)
	}
	if len(runs) != 50 {
		t.Fatalf("expected 50 runs after pruning, got %d", len(runs))
	}
	if runs[0].LogOutput != "run-55" {
		t.Fatalf("expected newest run-55 first, got %q", runs[0].LogOutput)
	}

	// Encrypted snapshot round-trip (kube_manifests included, kube_manifest_runs excluded)
	snap, err := src.ExportSnapshot()
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	if len(snap.KubeManifests) != 1 || snap.KubeManifests[0].Name != "web-app" {
		t.Fatalf("expected 1 manifest in snapshot, got %+v", snap.KubeManifests)
	}

	dstPath := filepath.Join(t.TempDir(), "dst.db")
	dst, err := Open(dstPath)
	if err != nil {
		t.Fatalf("open dst db: %v", err)
	}
	t.Cleanup(func() { _ = dst.Close() })

	if err := dst.ImportSnapshot(snap); err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}
	restored, err := dst.ListKubeManifests()
	if err != nil {
		t.Fatalf("ListKubeManifests: %v", err)
	}
	if len(restored) != 1 || restored[0].Description != "updated" {
		t.Fatalf("unexpected restored manifests: %+v", restored)
	}
	restoredRuns, err := dst.ListKubeManifestRuns(restored[0].ID, 50)
	if err != nil {
		t.Fatalf("ListKubeManifestRuns: %v", err)
	}
	if len(restoredRuns) != 0 {
		t.Fatalf("expected 0 runs in restored snapshot, got %d", len(restoredRuns))
	}
}
