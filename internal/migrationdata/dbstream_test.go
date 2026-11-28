package migrationdata

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func pgSpec(srcPw, dstPw string) DBSpec {
	return DBSpec{
		Engine: "postgres", Database: "app_prod",
		Source: DBEndpoint{Host: "127.0.0.1", Port: 5432, User: "app", Password: srcPw},
		Target: DBEndpoint{Host: "127.0.0.1", Port: 5432, User: "app", Password: dstPw},
	}
}

const testCred = "/dev/shm/pantau-cred.test01"

// Passwords never reach a command line or an environment variable: the commands name a file only.
func TestDBCommandsNameTheFileAndCarryNoPassword(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		spec   DBSpec
		cmd    string
		prefix string // the first word after the trap
	}{
		{name: "postgres dump", spec: pgSpec("s3cr3t", "x"), cmd: DumpCommand(pgSpec("s3cr3t", "x"), testCred), prefix: "PGPASSFILE='" + testCred + "' pg_dump "},
		{name: "postgres restore", spec: pgSpec("x", "s3cr3t"), cmd: RestoreCommand(pgSpec("x", "s3cr3t"), testCred), prefix: "PGPASSFILE='" + testCred + "' pg_restore "},
		{name: "mysql dump", spec: DBSpec{Engine: "mysql", Database: "app", Source: DBEndpoint{Host: "h", Port: 3306, User: "u", Password: "s3cr3t"}},
			cmd: DumpCommand(DBSpec{Engine: "mysql", Database: "app", Source: DBEndpoint{Host: "h", Port: 3306, User: "u", Password: "s3cr3t"}}, testCred), prefix: "mysqldump --defaults-extra-file='" + testCred + "' "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if strings.Contains(tt.cmd, "s3cr3t") {
				t.Fatalf("the password leaked into the command: %q", tt.cmd)
			}
			if strings.Contains(tt.cmd, "PGPASSWORD") || strings.Contains(tt.cmd, "MYSQL_PWD") {
				t.Fatalf("an environment password is still used: %q", tt.cmd)
			}
			if !strings.HasPrefix(tt.cmd, "trap 'rm -f "+testCred+"' EXIT INT TERM; "+tt.prefix) {
				t.Fatalf("command = %q, want a trap that removes the file, then %q", tt.cmd, tt.prefix)
			}
		})
	}
}

// Quoting in the credential files: a colon or backslash in a password must not break the format.
func TestCredentialFileFormats(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		got  string
		want string
	}{
		{name: "pgpass plain", got: pgpassLine(DBEndpoint{Host: "db", Port: 5432, User: "app", Password: "pw"}, "orders"), want: "db:5432:orders:app:pw\n"},
		{name: "pgpass escapes colon and backslash", got: pgpassLine(DBEndpoint{Host: "db", Port: 5432, User: "app", Password: `a:b\c`}, "orders"), want: `db:5432:orders:app:a\:b\\c` + "\n"},
		{name: "mysql plain", got: mysqlOptionFile("pw"), want: "[client]\npassword=\"pw\"\n"},
		{name: "mysql escapes quote and backslash", got: mysqlOptionFile(`a"b\c`), want: "[client]\npassword=\"a\\\"b\\\\c\"\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.got != tt.want {
				t.Fatalf("got %q, want %q", tt.got, tt.want)
			}
		})
	}
}

// responder answers the probes of a healthy source or target: CLI present, connection up, the given size.
func responder(cliName string, size string, connectOK bool) func(cmd string) (string, int) {
	return func(cmd string) (string, int) {
		switch {
		case strings.Contains(cmd, "mktemp"):
			return testCred + "\n", 0
		case strings.Contains(cmd, "command -v "):
			if strings.Contains(cmd, cliName) {
				return "yes", 0
			}
			return "no", 0
		case strings.Contains(cmd, "select 1") || strings.Contains(cmd, "SELECT 1"):
			if connectOK {
				return "1", 0
			}
			return "", 2
		case strings.Contains(cmd, "pg_database_size") || strings.Contains(cmd, "information_schema") && strings.Contains(cmd, "data_length"):
			return size, 0
		case strings.Contains(cmd, "count(*)") || strings.Contains(cmd, "COUNT(*)"):
			return "0", 0
		}
		return "", 0
	}
}

func TestDBStreamDryRunReady(t *testing.T) {
	t.Parallel()
	src := &fakeHost{respond: responder("pg_dump", "1234", true)}
	dst := &fakeHost{respond: responder("pg_restore", "99", true)}
	dr, err := DBStreamDryRun(context.Background(), src, dst, pgSpec("s", "t"))
	if err != nil {
		t.Fatal(err)
	}
	if !dr.Ready || !dr.SourceCLI || !dr.TargetCLI || dr.SourceBytes != 1234 || dr.TargetBytes != 99 || !dr.ReplacesTarget {
		t.Fatalf("dry run = %+v", dr)
	}
	if len(dr.Warnings) != 0 {
		t.Fatalf("an empty target must not warn: %v", dr.Warnings)
	}
}

// A target that already holds tables is allowed, but the dry run says so before the restore replaces them.
func TestDBStreamDryRunWarnsOnNonEmptyTarget(t *testing.T) {
	t.Parallel()
	src := &fakeHost{respond: responder("pg_dump", "1", true)}
	dst := &fakeHost{respond: func(cmd string) (string, int) {
		if strings.Contains(cmd, "count(*)") {
			return "7", 0
		}
		return responder("pg_restore", "1", true)(cmd)
	}}
	dr, err := DBStreamDryRun(context.Background(), src, dst, pgSpec("s", "t"))
	if err != nil {
		t.Fatal(err)
	}
	if !dr.Ready || dr.TargetTables != 7 || len(dr.Warnings) != 1 || !strings.Contains(dr.Warnings[0], "7 table(s)") {
		t.Fatalf("dry run = %+v", dr)
	}
}

func TestDBStreamDryRunProblems(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		src  *fakeHost
		dst  *fakeHost
		want string
	}{
		{
			name: "dump tool missing on the source",
			src:  &fakeHost{respond: responder("nothing", "0", true)},
			dst:  &fakeHost{respond: responder("pg_restore", "0", true)},
			want: "pg_dump is not installed on the source host",
		},
		{
			name: "target refuses the connection",
			src:  &fakeHost{respond: responder("pg_dump", "0", true)},
			dst:  &fakeHost{respond: responder("pg_restore", "0", false)},
			want: "the target database does not accept the connection",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dr, err := DBStreamDryRun(context.Background(), tt.src, tt.dst, pgSpec("s", "t"))
			if err != nil {
				t.Fatal(err)
			}
			if dr.Ready {
				t.Fatal("a host with problems must not be ready")
			}
			if !strings.Contains(strings.Join(dr.Problems, "\n"), tt.want) {
				t.Fatalf("problems = %v, want %q", dr.Problems, tt.want)
			}
		})
	}
}

// Without a ready dry run no byte is streamed: the refusal happens before the dump starts.
func TestDBStreamRefusesWhenNotReady(t *testing.T) {
	t.Parallel()
	src := &fakeHost{respond: responder("nothing", "0", true)}
	dst := &fakeHost{respond: responder("pg_restore", "0", true)}
	_, err := DBStream(context.Background(), src, dst, pgSpec("s", "t"), nil)
	if err == nil || !strings.Contains(err.Error(), "dry run found problems") {
		t.Fatalf("err = %v, want the dry-run refusal", err)
	}
	for _, c := range src.cmds {
		if strings.Contains(c, "pg_dump") && !strings.Contains(c, "command -v") {
			t.Fatalf("the dump must not start: %q", c)
		}
	}
}

// The full copy: the password lives in each host's credential file only, the data streams, and both files are removed.
func TestDBStreamEndToEndKeepsPasswordsInFilesOnly(t *testing.T) {
	t.Parallel()
	src := &fakeHost{respond: responder("pg_dump", "1", true), pipeOut: "DUMPBYTES"}
	dst := &fakeHost{respond: responder("pg_restore", "1", true)}
	n, err := DBStream(context.Background(), src, dst, pgSpec("src-secret", "dst-secret"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len("DUMPBYTES")) || dst.received.String() != "DUMPBYTES" {
		t.Fatalf("moved %d, received %q", n, dst.received.String())
	}
	for label, h := range map[string]*fakeHost{"source": src, "target": dst} {
		for _, c := range h.cmds {
			if strings.Contains(c, "src-secret") || strings.Contains(c, "dst-secret") {
				t.Fatalf("%s command carries a password: %q", label, c)
			}
		}
		removed := false
		for _, c := range h.cmds {
			if strings.HasPrefix(c, "rm -f '"+testCred+"'") {
				removed = true
			}
		}
		if !removed {
			t.Fatalf("%s credential file was not removed: %v", label, h.cmds)
		}
	}
	if len(src.written) == 0 || !strings.Contains(src.written[0], "src-secret") || !strings.Contains(dst.written[0], "dst-secret") {
		t.Fatalf("the passwords must be written to the credential files: src=%v dst=%v", src.written, dst.written)
	}
}

// A password that shows up in an error must be masked before the error leaves this package.
func TestDBStreamScrubsPasswordFromErrors(t *testing.T) {
	t.Parallel()
	src := &fakeHost{respond: responder("pg_dump", "1", true), pipeOut: "x", pipeFail: errors.New("pg_dump: password for src-secret-value rejected")}
	dst := &fakeHost{respond: responder("pg_restore", "1", true)}
	_, err := DBStream(context.Background(), src, dst, pgSpec("src-secret-value", "t"), nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "src-secret-value") || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("the error leaks the password: %v", err)
	}
}

func TestDBSpecValidateRefusesInjection(t *testing.T) {
	t.Parallel()
	bad := pgSpec("s", "t")
	bad.Database = "app; rm -rf /"
	if err := bad.Validate(); err == nil {
		t.Fatal("a hostile database name must be refused")
	}
	badEngine := pgSpec("s", "t")
	badEngine.Engine = "oracle"
	if err := badEngine.Validate(); err == nil {
		t.Fatal("an unknown engine must be refused")
	}
}

// A credential path that the host reports must match the shape this package creates, or it is refused.
func TestCredFileRefusesUnexpectedPath(t *testing.T) {
	t.Parallel()
	h := &fakeHost{respond: func(string) (string, int) { return "/etc/passwd\n", 0 }}
	if _, err := newCredFile(h, "pw"); err == nil {
		t.Fatal("a path outside the credential pattern must be refused")
	}
}
