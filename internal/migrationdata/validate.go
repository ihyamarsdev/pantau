// Package migrationdata moves service data between two hosts or two clouds for a migration item: a database dump
// streamed into a restore, a Docker named volume streamed into another, and an object copy from GCS into S3. Every
// byte flows through a memory pipe; nothing is written to the Pantau server's disk. Every name that reaches a shell
// command or a URL is checked against a strict allowlist first.
package migrationdata

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	dbNameRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
	volumeRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	imageRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:@-]{0,199}$`)
	hostRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
	userRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}$`)
	bucketRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,61}[a-z0-9]$`)
	prefixRe   = regexp.MustCompile(`^[A-Za-z0-9_./-]{0,512}$`)
	passwordRe = regexp.MustCompile("^[^\x00\r\n]{1,256}$")
)

// ValidDBName accepts identifiers only: no quotes, spaces, slashes, dashes or dots.
func ValidDBName(s string) error {
	if !dbNameRe.MatchString(s) {
		return fmt.Errorf("invalid database name %q: letters, digits and underscores, starting with a letter or underscore", s)
	}
	return nil
}

// ValidVolume accepts a Docker named volume or container name. A leading dash is refused so it can never read as an option.
func ValidVolume(s string) error {
	if !volumeRe.MatchString(s) || strings.Contains(s, "..") {
		return fmt.Errorf("invalid volume name %q", s)
	}
	return nil
}

// ValidImage accepts a container image reference such as alpine:3.20 or ghcr.io/org/tool:1.2.
func ValidImage(s string) error {
	if !imageRe.MatchString(s) || strings.Contains(s, "..") {
		return fmt.Errorf("invalid image reference %q", s)
	}
	return nil
}

// ValidHost accepts a host name or IP address.
func ValidHost(s string) error {
	if !hostRe.MatchString(s) || strings.Contains(s, "..") {
		return fmt.Errorf("invalid host %q", s)
	}
	return nil
}

// ValidUser accepts a database login name.
func ValidUser(s string) error {
	if !userRe.MatchString(s) {
		return fmt.Errorf("invalid database user %q", s)
	}
	return nil
}

// ValidPort accepts a TCP port number.
func ValidPort(p int) error {
	if p < 1 || p > 65535 {
		return fmt.Errorf("invalid port %d", p)
	}
	return nil
}

// ValidPassword accepts a secret that fits on one line. It is only ever passed as an environment value.
func ValidPassword(s string) error {
	if !passwordRe.MatchString(s) {
		return errors.New("the password is empty, too long or contains a line break")
	}
	return nil
}

// ValidBucket accepts a GCS or S3 bucket name.
func ValidBucket(s string) error {
	if !bucketRe.MatchString(s) || strings.Contains(s, "..") {
		return fmt.Errorf("invalid bucket name %q", s)
	}
	return nil
}

// ValidPrefix accepts an object-key prefix. The empty prefix means the whole bucket. Dot segments and leading slashes are refused.
func ValidPrefix(s string) error {
	if !prefixRe.MatchString(s) || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "-") {
		return fmt.Errorf("invalid prefix %q", s)
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." || seg == "." {
			return fmt.Errorf("invalid prefix %q: dot segments are not allowed", s)
		}
	}
	return nil
}

// shellQuote wraps s in single quotes so the shell reads it as one literal word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
