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

// Passwords travel in the environment only: they never appear as an argument of the command.
func TestDBCommandsKeepPasswordOutOfArgv(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		spec   DBSpec
		prefix string
	}{
		{name: "postgres dump", spec: pgSpec("s3cr3t", "x"), prefix: "PGPASSWORD='s3cr3t' pg_dump "},
		{name: "mysql dump", spec: DBSpec{Engine: "mysql", Database: "app", Source: DBEndpoint{Host: "h", Port: 3306, User: "u", Password: "s3cr3t"}}, prefix: "MYSQL_PWD='s3cr3t' mysqldump "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := DumpCommand(tt.spec)
			if !strings.HasPrefix(cmd, tt.prefix) {
				t.Fatalf("command = %q, want prefix %q", cmd, tt.prefix)
			}
			if strings.Count(cmd, "s3cr3t") != 1 {
				t.Fatalf("the password must appear once, in the env prefix: %q", cmd)
			}
		})
	}
}

// A password with a quote in it must stay one shell word.
func TestDBCommandQuotesPasswordAsOneWord(t *testing.T) {
	t.Parallel()
	cmd := DumpCommand(pgSpec("a'b c", "x"))
	if !strings.HasPrefix(cmd, `PGPASSWORD='a'\''b c' pg_dump`) {
		t.Fatalf("quoting is wrong: %q", cmd)
	}
}

// responder answers the probes of a healthy source or target: CLI present, connection up, the given size.
func responder(cliName string, size string, connectOK bool) func(cmd string) (string, int) {
	return func(cmd string) (string, int) {
		switch {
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
		case strings.Contains(cmd, "pg_database_size") || strings.Contains(cmd, "information_schema"):
			return size, 0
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

func TestDBStreamEndToEnd(t *testing.T) {
	t.Parallel()
	src := &fakeHost{respond: responder("pg_dump", "1", true), pipeOut: "DUMPBYTES"}
	dst := &fakeHost{respond: responder("pg_restore", "1", true)}
	n, err := DBStream(context.Background(), src, dst, pgSpec("s", "t"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len("DUMPBYTES")) || dst.received.String() != "DUMPBYTES" {
		t.Fatalf("moved %d, received %q", n, dst.received.String())
	}
}

// A password that shows up in an error must be masked before the error leaves this package.
func TestDBStreamScrubsPasswordFromErrors(t *testing.T) {
	t.Parallel()
	src := &fakeHost{respond: responder("pg_dump", "1", true), pipeOut: "x", pipeFail: errors.New("pg_dump: password for s3cr3t-value rejected")}
	dst := &fakeHost{respond: responder("pg_restore", "1", true)}
	_, err := DBStream(context.Background(), src, dst, pgSpec("s3cr3t-value", "t"), nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "s3cr3t-value") || !strings.Contains(err.Error(), "[REDACTED]") {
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
