package migrationdata

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// DBEndpoint is one side of a database copy, as seen from the host it runs on (usually 127.0.0.1 on that host).
type DBEndpoint struct {
	Host     string
	Port     int
	User     string
	Password string
}

// DBSpec describes a database copy. Engine is "postgres" or "mysql".
type DBSpec struct {
	Engine   string
	Database string
	Source   DBEndpoint
	Target   DBEndpoint
}

// Validate checks every field that reaches a command line. Passwords are checked only for shape, never echoed.
func (s DBSpec) Validate() error {
	switch s.Engine {
	case "postgres", "mysql":
	default:
		return fmt.Errorf("engine must be postgres or mysql, not %q", s.Engine)
	}
	if err := ValidDBName(s.Database); err != nil {
		return err
	}
	for label, ep := range map[string]DBEndpoint{"source": s.Source, "target": s.Target} {
		if err := ValidHost(ep.Host); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		if err := ValidPort(ep.Port); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		if err := ValidUser(ep.User); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		if err := ValidPassword(ep.Password); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
	}
	return nil
}

// envPrefix passes the password as an environment value, so it is not part of argv.
func envPrefix(engine string, ep DBEndpoint) string {
	if engine == "postgres" {
		return "PGPASSWORD=" + shellQuote(ep.Password) + " "
	}
	return "MYSQL_PWD=" + shellQuote(ep.Password) + " "
}

// DumpCommand is the command that runs on the source host and writes the dump to stdout.
func DumpCommand(s DBSpec) string {
	port := strconv.Itoa(s.Source.Port)
	if s.Engine == "postgres" {
		return envPrefix("postgres", s.Source) + "pg_dump --format=custom --no-owner --no-acl" +
			" -h " + s.Source.Host + " -p " + port + " -U " + s.Source.User + " " + s.Database
	}
	return envPrefix("mysql", s.Source) + "mysqldump --single-transaction --routines --triggers" +
		" -h " + s.Source.Host + " -P " + port + " -u " + s.Source.User + " " + s.Database
}

// RestoreCommand is the command that runs on the target host and reads the dump from stdin.
// The restore replaces the objects of the target database, so it is only ever run after a dry run and an approval.
func RestoreCommand(s DBSpec) string {
	port := strconv.Itoa(s.Target.Port)
	if s.Engine == "postgres" {
		return envPrefix("postgres", s.Target) + "pg_restore --no-owner --no-acl --clean --if-exists" +
			" -h " + s.Target.Host + " -p " + port + " -U " + s.Target.User + " -d " + s.Database
	}
	return envPrefix("mysql", s.Target) + "mysql -h " + s.Target.Host + " -P " + port + " -u " + s.Target.User + " " + s.Database
}

// sizeCommand prints the database size in bytes on one endpoint.
func sizeCommand(s DBSpec, ep DBEndpoint) string {
	port := strconv.Itoa(ep.Port)
	if s.Engine == "postgres" {
		return envPrefix("postgres", ep) + "psql -h " + ep.Host + " -p " + port + " -U " + ep.User + " -d " + s.Database +
			" -Atc " + shellQuote("select pg_database_size(current_database())")
	}
	return envPrefix("mysql", ep) + "mysql -h " + ep.Host + " -P " + port + " -u " + ep.User + " -N -e " +
		shellQuote("SELECT COALESCE(SUM(data_length+index_length),0) FROM information_schema.tables WHERE table_schema='"+s.Database+"'")
}

// connectCommand proves the endpoint answers and the account can log in.
func connectCommand(s DBSpec, ep DBEndpoint) string {
	port := strconv.Itoa(ep.Port)
	if s.Engine == "postgres" {
		return envPrefix("postgres", ep) + "psql -h " + ep.Host + " -p " + port + " -U " + ep.User + " -d " + s.Database + " -Atc 'select 1'"
	}
	return envPrefix("mysql", ep) + "mysql -h " + ep.Host + " -P " + port + " -u " + ep.User + " -N -e 'SELECT 1' " + s.Database
}

// cliCommand reports whether a client binary exists on the host.
func cliCommand(name string) string {
	return "command -v " + name + " >/dev/null 2>&1 && echo yes || echo no"
}

// DBDryRun is what a database copy would do, decided without moving any data.
type DBDryRun struct {
	Engine          string   `json:"engine"`
	Database        string   `json:"database"`
	SourceCLI       bool     `json:"source_cli"`
	TargetCLI       bool     `json:"target_cli"`
	SourceReachable bool     `json:"source_reachable"`
	TargetReachable bool     `json:"target_reachable"`
	SourceBytes     int64    `json:"source_bytes"`
	TargetBytes     int64    `json:"target_bytes"`
	ReplacesTarget  bool     `json:"replaces_target"` // the restore drops and recreates objects in the target database
	Ready           bool     `json:"ready"`
	Problems        []string `json:"problems"`
}

// DBStreamDryRun checks the CLIs, the connections and the sizes without copying anything.
func DBStreamDryRun(ctx context.Context, src, dst Execer, s DBSpec) (DBDryRun, error) {
	if err := s.Validate(); err != nil {
		return DBDryRun{}, err
	}
	out := DBDryRun{Engine: s.Engine, Database: s.Database, ReplacesTarget: true, Problems: []string{}}
	secrets := []string{s.Source.Password, s.Target.Password}
	check := func(e Execer, cmd string) (string, error) {
		o, errOut, code, err := e.Exec(cmd)
		if err != nil {
			return "", errors.New(scrubSecrets(err.Error(), secrets...))
		}
		if code != 0 {
			return strings.TrimSpace(o), fmt.Errorf("exit %d: %s", code, scrubSecrets(strings.TrimSpace(errOut), secrets...))
		}
		return strings.TrimSpace(o), nil
	}

	srcDumper, dstRestorer := "pg_dump", "pg_restore"
	if s.Engine == "mysql" {
		srcDumper, dstRestorer = "mysqldump", "mysql"
	}
	if o, err := check(src, cliCommand(srcDumper)); err != nil || o != "yes" {
		out.Problems = append(out.Problems, srcDumper+" is not installed on the source host")
	} else {
		out.SourceCLI = true
	}
	if o, err := check(dst, cliCommand(dstRestorer)); err != nil || o != "yes" {
		out.Problems = append(out.Problems, dstRestorer+" is not installed on the target host")
	} else {
		out.TargetCLI = true
	}

	if _, err := check(src, connectCommand(s, s.Source)); err != nil {
		out.Problems = append(out.Problems, "the source database does not accept the connection: "+err.Error())
	} else {
		out.SourceReachable = true
	}
	if _, err := check(dst, connectCommand(s, s.Target)); err != nil {
		out.Problems = append(out.Problems, "the target database does not accept the connection: "+err.Error())
	} else {
		out.TargetReachable = true
	}

	if out.SourceReachable {
		if o, err := check(src, sizeCommand(s, s.Source)); err == nil {
			out.SourceBytes, _ = strconv.ParseInt(o, 10, 64)
		}
	}
	if out.TargetReachable {
		if o, err := check(dst, sizeCommand(s, s.Target)); err == nil {
			out.TargetBytes, _ = strconv.ParseInt(o, 10, 64)
		}
	}
	out.Ready = len(out.Problems) == 0
	return out, ctx.Err()
}

// DBStream copies the database: the dump streams from the source host into the restore on the target host. It refuses
// to run unless the dry run is ready, and it returns the bytes moved. Errors and progress carry no password.
func DBStream(ctx context.Context, src, dst Execer, s DBSpec, progress func(n int64)) (int64, error) {
	if err := s.Validate(); err != nil {
		return 0, err
	}
	// Second line of defence after the web layer: a copy never starts on a host that the dry run found not ready.
	dr, err := DBStreamDryRun(ctx, src, dst, s)
	if err != nil {
		return 0, err
	}
	if !dr.Ready {
		return 0, fmt.Errorf("the dry run found problems: %s", strings.Join(dr.Problems, "; "))
	}
	n, err := Stream(ctx, src, dst, DumpCommand(s), RestoreCommand(s), progress)
	if err != nil {
		return n, errors.New(scrubSecrets(err.Error(), s.Source.Password, s.Target.Password))
	}
	return n, nil
}
