package migrationdata

import (
	"context"
	"strings"
	"testing"
)

func volSpec() VolumeSpec {
	return VolumeSpec{SourceVolume: "app_data", TargetVolume: "app_copy", Image: "alpine:3.20"}
}

// volumeResponder answers the probes: the source volume exists, the target does not, and the manifests are given.
func volumeResponder(srcWriters, dstManifest, srcManifest string) func(cmd string) (string, int) {
	return func(cmd string) (string, int) {
		switch {
		case strings.Contains(cmd, "volume inspect app_data"):
			return "yes", 0
		case strings.Contains(cmd, "volume inspect app_copy"):
			return "no", 0
		case strings.Contains(cmd, "docker ps --filter volume=app_data"):
			return srcWriters, 0
		case strings.Contains(cmd, "docker ps --filter volume=app_copy"):
			return "", 0
		case strings.Contains(cmd, "wc -l"):
			return "3\n4096", 0
		case strings.Contains(cmd, "sha256sum"):
			if strings.Contains(cmd, "app_copy") {
				return dstManifest, 0
			}
			return srcManifest, 0
		}
		return "", 0
	}
}

func TestVolumeDryRunBlocksOnRunningWriters(t *testing.T) {
	t.Parallel()
	src := &fakeHost{respond: volumeResponder("postgres-1", "", "")}
	dst := &fakeHost{respond: volumeResponder("", "", "")}
	dr, err := VolumeDryRunCheck(context.Background(), src, dst, volSpec())
	if err != nil {
		t.Fatal(err)
	}
	if dr.Ready || len(dr.SourceWriters) != 1 || dr.SourceWriters[0] != "postgres-1" {
		t.Fatalf("a writing container must block the copy: %+v", dr)
	}
	if dr.SourceFiles != 3 || dr.SourceBytes != 4096 {
		t.Fatalf("sizes = %d files, %d bytes", dr.SourceFiles, dr.SourceBytes)
	}
}

func TestVolumeDryRunReadyWhenQuiet(t *testing.T) {
	t.Parallel()
	src := &fakeHost{respond: volumeResponder("", "", "")}
	dst := &fakeHost{respond: volumeResponder("", "", "")}
	dr, err := VolumeDryRunCheck(context.Background(), src, dst, volSpec())
	if err != nil {
		t.Fatal(err)
	}
	if !dr.Ready || dr.TargetExists {
		t.Fatalf("a quiet source into a new target must be ready: %+v", dr)
	}
}

func TestVolumeCopyStreamsAndVerifies(t *testing.T) {
	t.Parallel()
	src := &fakeHost{respond: volumeResponder("", "", "abc123  -"), pipeOut: "TARBALL"}
	dst := &fakeHost{respond: func(cmd string) (string, int) {
		if strings.Contains(cmd, "sha256sum") {
			return "abc123  -", 0
		}
		return volumeResponder("", "", "")(cmd)
	}}
	res, err := VolumeCopy(context.Background(), src, dst, volSpec(), nil)
	if err != nil {
		t.Fatalf("copy: %v", err)
	}
	if res.BytesMoved != int64(len("TARBALL")) || dst.received.String() != "TARBALL" || res.Manifest != "abc123" {
		t.Fatalf("result = %+v, received %q", res, dst.received.String())
	}
}

func TestVolumeCopyReportsChecksumMismatch(t *testing.T) {
	t.Parallel()
	src := &fakeHost{respond: volumeResponder("", "", "abc123  -"), pipeOut: "TARBALL"}
	dst := &fakeHost{respond: func(cmd string) (string, int) {
		if strings.Contains(cmd, "sha256sum") {
			return "ffffff  -", 0
		}
		return volumeResponder("", "", "")(cmd)
	}}
	_, err := VolumeCopy(context.Background(), src, dst, volSpec(), nil)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v, want a checksum mismatch", err)
	}
}

func TestVolumeSpecRefusesHostileNames(t *testing.T) {
	t.Parallel()
	for _, v := range []VolumeSpec{
		{SourceVolume: "app; reboot", TargetVolume: "x", Image: "alpine:3.20"},
		{SourceVolume: "-v", TargetVolume: "x", Image: "alpine:3.20"},
		{SourceVolume: "x", TargetVolume: "y", Image: "alpine:3.20 && id"},
	} {
		if err := v.Validate(); err == nil {
			t.Fatalf("hostile spec accepted: %+v", v)
		}
	}
}
