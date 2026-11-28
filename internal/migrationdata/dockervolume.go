package migrationdata

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// VolumeSpec copies one Docker named volume from the source host to a volume on the target host.
type VolumeSpec struct {
	SourceVolume string
	TargetVolume string
	Image        string // helper image that runs tar and sha256sum; it must be present or pullable on both hosts
}

// Validate checks every name that reaches a docker command.
func (v VolumeSpec) Validate() error {
	if err := ValidVolume(v.SourceVolume); err != nil {
		return fmt.Errorf("source: %w", err)
	}
	if err := ValidVolume(v.TargetVolume); err != nil {
		return fmt.Errorf("target: %w", err)
	}
	return ValidImage(v.Image)
}

// volumeArchive streams the volume as a gzip tar on stdout. The source mount is read-only.
func volumeArchive(v VolumeSpec) string {
	return "docker run --rm -v " + v.SourceVolume + ":/src:ro " + v.Image + " tar -czf - -C /src ."
}

// volumeRestore unpacks the stream into the target volume. The volume is created when it does not exist yet.
func volumeRestore(v VolumeSpec) string {
	return "docker volume create " + v.TargetVolume + " >/dev/null && docker run --rm -i -v " + v.TargetVolume + ":/dst " +
		v.Image + " tar -xzf - -C /dst"
}

// manifestCommand prints one hash over every file path and content of a volume: it fails the check when a single byte
// or name differs. The volume is mounted read-only at /data on both sides, so the paths compare equal.
func manifestCommand(image, volume string) string {
	inner := "cd /data && find . -type f -exec sha256sum {} \\; | sort -k2 | sha256sum"
	return "docker run --rm -v " + volume + ":/data:ro " + image + " sh -c " + shellQuote(inner)
}

// countCommand prints the number of regular files and the total size in bytes of a volume.
func countCommand(image, volume string) string {
	inner := "find /data -type f | wc -l; du -sb /data | cut -f1"
	return "docker run --rm -v " + volume + ":/data:ro " + image + " sh -c " + shellQuote(inner)
}

// writersCommand lists running containers that have the volume mounted.
func writersCommand(volume string) string {
	return "docker ps --filter volume=" + volume + " --format '{{.Names}}'"
}

// VolumeDryRun is what a volume copy would do: the volumes, the writers, the sizes. Nothing is copied.
type VolumeDryRun struct {
	SourceExists   bool     `json:"source_exists"`
	SourceFiles    int64    `json:"source_files"`
	SourceBytes    int64    `json:"source_bytes"`
	SourceWriters  []string `json:"source_writers"`
	TargetExists   bool     `json:"target_exists"`
	TargetFiles    int64    `json:"target_files"`
	TargetWriters  []string `json:"target_writers"`
	TargetNonEmpty bool     `json:"target_non_empty"` // the restore overwrites files with the same names but keeps the rest
	Ready          bool     `json:"ready"`
	Problems       []string `json:"problems"`
}

// VolumeDryRunCheck inspects both volumes without copying anything.
func VolumeDryRunCheck(ctx context.Context, src, dst Execer, v VolumeSpec) (VolumeDryRun, error) {
	if err := v.Validate(); err != nil {
		return VolumeDryRun{}, err
	}
	out := VolumeDryRun{Problems: []string{}, SourceWriters: []string{}, TargetWriters: []string{}}
	run := func(e Execer, cmd string) (string, error) {
		o, errOut, code, err := e.Exec(cmd)
		if err != nil {
			return "", err
		}
		if code != 0 {
			return "", fmt.Errorf("exit %d: %s", code, strings.TrimSpace(errOut))
		}
		return strings.TrimSpace(o), nil
	}

	if o, err := run(src, "docker volume inspect "+v.SourceVolume+" >/dev/null 2>&1 && echo yes || echo no"); err != nil || o != "yes" {
		out.Problems = append(out.Problems, "the source volume "+v.SourceVolume+" does not exist")
	} else {
		out.SourceExists = true
	}
	if o, err := run(src, writersCommand(v.SourceVolume)); err == nil && o != "" {
		out.SourceWriters = strings.Fields(o)
		out.Problems = append(out.Problems, "containers are writing to the source volume: "+strings.Join(out.SourceWriters, ", ")+" (stop them first)")
	}
	if out.SourceExists {
		if o, err := run(src, countCommand(v.Image, v.SourceVolume)); err != nil {
			out.Problems = append(out.Problems, "cannot size the source volume: "+err.Error())
		} else if files, bytes, ok := parseCount(o); ok {
			out.SourceFiles, out.SourceBytes = files, bytes
		}
	}

	if o, err := run(dst, "docker volume inspect "+v.TargetVolume+" >/dev/null 2>&1 && echo yes || echo no"); err == nil && o == "yes" {
		out.TargetExists = true
	}
	if o, err := run(dst, writersCommand(v.TargetVolume)); err == nil && o != "" {
		out.TargetWriters = strings.Fields(o)
		out.Problems = append(out.Problems, "containers are writing to the target volume: "+strings.Join(out.TargetWriters, ", ")+" (stop them first)")
	}
	if out.TargetExists {
		if o, err := run(dst, countCommand(v.Image, v.TargetVolume)); err == nil {
			if files, _, ok := parseCount(o); ok {
				out.TargetFiles = files
				out.TargetNonEmpty = files > 0
			}
		}
	}
	out.Ready = len(out.Problems) == 0
	return out, ctx.Err()
}

// parseCount reads the two lines of countCommand: a file count, then bytes.
func parseCount(o string) (files, bytes int64, ok bool) {
	lines := strings.Fields(o)
	if len(lines) < 2 {
		return 0, 0, false
	}
	f, err1 := strconv.ParseInt(lines[0], 10, 64)
	b, err2 := strconv.ParseInt(lines[1], 10, 64)
	return f, b, err1 == nil && err2 == nil
}

// VolumeCopyResult is the outcome of a copy that passed its checksum comparison.
type VolumeCopyResult struct {
	BytesMoved int64  `json:"bytes_moved"`
	Manifest   string `json:"manifest"` // the hash both sides agreed on
	Files      int64  `json:"files"`
}

// VolumeCopy streams the volume and then compares the manifest of both volumes. It refuses to start unless the dry run is
// ready, and it reports a mismatch as an error so the operator sees a copy that did not verify.
func VolumeCopy(ctx context.Context, src, dst Execer, v VolumeSpec, progress func(n int64)) (VolumeCopyResult, error) {
	dr, err := VolumeDryRunCheck(ctx, src, dst, v)
	if err != nil {
		return VolumeCopyResult{}, err
	}
	if !dr.Ready {
		return VolumeCopyResult{}, fmt.Errorf("the dry run found problems: %s", strings.Join(dr.Problems, "; "))
	}
	moved, err := Stream(ctx, src, dst, volumeArchive(v), volumeRestore(v), progress)
	if err != nil {
		return VolumeCopyResult{BytesMoved: moved}, err
	}

	srcHash, _, _, err := src.Exec(manifestCommand(v.Image, v.SourceVolume))
	if err != nil {
		return VolumeCopyResult{BytesMoved: moved}, fmt.Errorf("source manifest: %w", err)
	}
	dstHash, _, _, err := dst.Exec(manifestCommand(v.Image, v.TargetVolume))
	if err != nil {
		return VolumeCopyResult{BytesMoved: moved}, fmt.Errorf("target manifest: %w", err)
	}
	srcSum := firstField(srcHash)
	if srcSum == "" || srcSum != firstField(dstHash) {
		return VolumeCopyResult{BytesMoved: moved}, errors.New("checksum mismatch: the target volume does not match the source")
	}
	return VolumeCopyResult{BytesMoved: moved, Manifest: srcSum, Files: dr.SourceFiles}, nil
}

func firstField(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}
