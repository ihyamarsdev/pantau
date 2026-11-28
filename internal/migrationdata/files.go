package migrationdata

import (
	"context"
	"path"
	"regexp"
	"strconv"
	"strings"
)

var absPathRe = regexp.MustCompile(`^/[A-Za-z0-9_./-]{1,512}$`)

// ValidAbsPath accepts an absolute path made of safe characters, with no dot segments.
func ValidAbsPath(p string) error {
	if !absPathRe.MatchString(p) {
		return errInvalidPath(p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return errInvalidPath(p)
		}
	}
	return nil
}

type errInvalidPath string

func (e errInvalidPath) Error() string {
	return "invalid path " + string(e) + ": absolute, safe characters, no .."
}

// FileDryRun is what a file copy would do: whether the source exists and how big it is, and whether the target folder exists.
type FileDryRun struct {
	SourceExists    bool     `json:"source_exists"`
	SourceBytes     int64    `json:"source_bytes"`
	TargetDirExists bool     `json:"target_dir_exists"`
	Ready           bool     `json:"ready"`
	Problems        []string `json:"problems"`
}

// FileDryRunCheck inspects the source path and the target folder without copying.
func FileDryRunCheck(ctx context.Context, src, dst Execer, srcPath, dstPath string) (FileDryRun, error) {
	if err := ValidAbsPath(srcPath); err != nil {
		return FileDryRun{}, err
	}
	if err := ValidAbsPath(dstPath); err != nil {
		return FileDryRun{}, err
	}
	out := FileDryRun{Problems: []string{}}
	if o, _, code, err := src.Exec("test -e " + shellQuote(srcPath) + " && du -sb " + shellQuote(srcPath) + " | cut -f1"); err == nil && code == 0 {
		out.SourceExists = true
		out.SourceBytes, _ = strconv.ParseInt(strings.TrimSpace(o), 10, 64)
	} else {
		out.Problems = append(out.Problems, "the source path does not exist on the source host")
	}
	if o, _, _, err := dst.Exec("test -d " + shellQuote(path.Dir(dstPath)) + " && echo yes || echo no"); err == nil && strings.TrimSpace(o) == "yes" {
		out.TargetDirExists = true
	}
	out.Ready = len(out.Problems) == 0
	return out, ctx.Err()
}
