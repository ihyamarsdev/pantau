package migrationdata

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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

// credPathRe matches only the temporary files this package creates, so a path from the host is never trusted blindly.
var credPathRe = regexp.MustCompile(`^/(dev/shm|tmp)/pantau-cred\.[A-Za-z0-9]{6,}$`)

// pgpassLine is one entry of a PGPASSFILE. Colons and backslashes in the fields are escaped with a backslash.
func pgpassLine(ep DBEndpoint, database string) string {
	return escapeField(ep.Host) + ":" + strconv.Itoa(ep.Port) + ":" + escapeField(database) + ":" +
		escapeField(ep.User) + ":" + escapeField(ep.Password) + "\n"
}

func escapeField(s string) string {
	return strings.NewReplacer(`\`, `\\`, `:`, `\:`).Replace(s)
}

// mysqlOptionFile is a [client] option file holding only the password. The value is double-quoted, with backslashes
// and double quotes escaped.
func mysqlOptionFile(password string) string {
	return "[client]\npassword=\"" + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(password) + "\"\n"
}

// credFile is a password file created on one host for the duration of one step. The password reaches the host as the
// standard input of a write, never as part of a command line or an environment variable, so it is absent from argv and
// /proc/<pid>/environ. The file is created with umask 077, which makes it 0600.
type credFile struct {
	e    Execer
	path string
}

// newCredFile creates the file on the host and writes content into it through stdin.
func newCredFile(e Execer, content string) (*credFile, error) {
	out, _, code, err := e.Exec(`d=/dev/shm; [ -d "$d" ] && [ -w "$d" ] || d=/tmp; umask 077; mktemp "$d/pantau-cred.XXXXXX"`)
	path := strings.TrimSpace(out)
	if err != nil || code != 0 || !credPathRe.MatchString(path) {
		return nil, errors.New("could not create a temporary credential file on the host")
	}
	c := &credFile{e: e, path: path}
	if err := e.PipeCommand("umask 077; cat > "+shellQuote(path), strings.NewReader(content), nil); err != nil {
		c.remove()
		return nil, errors.New("could not write the temporary credential file on the host")
	}
	return c, nil
}

// remove deletes the file. It is safe to call twice.
func (c *credFile) remove() {
	if c != nil {
		_, _, _, _ = c.e.Exec("rm -f " + shellQuote(c.path))
	}
}

// guard prefixes a command so the file is removed when the shell exits, whatever the outcome of the command.
func guard(path, cmd string) string {
	return "trap 'rm -f " + path + "' EXIT INT TERM; " + cmd
}

// credentialFor returns the password file content for one endpoint of the spec.
func credentialFor(s DBSpec, ep DBEndpoint) string {
	if s.Engine == "postgres" {
		return pgpassLine(ep, s.Database)
	}
	return mysqlOptionFile(ep.Password)
}

// DumpCommand is the command that runs on the source host and writes the dump to stdout. credPath is the password file
// created on that host.
func DumpCommand(s DBSpec, credPath string) string {
	port := strconv.Itoa(s.Source.Port)
	if s.Engine == "postgres" {
		return guard(credPath, "PGPASSFILE="+shellQuote(credPath)+" pg_dump --format=custom --no-owner --no-acl"+
			" -h "+s.Source.Host+" -p "+port+" -U "+s.Source.User+" "+s.Database)
	}
	return guard(credPath, "mysqldump --defaults-extra-file="+shellQuote(credPath)+" --single-transaction --routines --triggers"+
		" -h "+s.Source.Host+" -P "+port+" -u "+s.Source.User+" "+s.Database)
}

// RestoreCommand is the command that runs on the target host and reads the dump from stdin. It replaces the objects of
// the target database, so it runs only after a dry run and an approval.
func RestoreCommand(s DBSpec, credPath string) string {
	port := strconv.Itoa(s.Target.Port)
	if s.Engine == "postgres" {
		return guard(credPath, "PGPASSFILE="+shellQuote(credPath)+" pg_restore --no-owner --no-acl --clean --if-exists"+
			" -h "+s.Target.Host+" -p "+port+" -U "+s.Target.User+" -d "+s.Database)
	}
	return guard(credPath, "mysql --defaults-extra-file="+shellQuote(credPath)+" -h "+s.Target.Host+" -P "+port+" -u "+s.Target.User+" "+s.Database)
}

// sizeCommand prints the database size in bytes on one endpoint.
func sizeCommand(s DBSpec, ep DBEndpoint, credPath string) string {
	port := strconv.Itoa(ep.Port)
	if s.Engine == "postgres" {
		return "PGPASSFILE=" + shellQuote(credPath) + " psql -h " + ep.Host + " -p " + port + " -U " + ep.User + " -d " + s.Database +
			" -Atc " + shellQuote("select pg_database_size(current_database())")
	}
	return "mysql --defaults-extra-file=" + shellQuote(credPath) + " -h " + ep.Host + " -P " + port + " -u " + ep.User + " -N -e " +
		shellQuote("SELECT COALESCE(SUM(data_length+index_length),0) FROM information_schema.tables WHERE table_schema='"+s.Database+"'")
}

// tablesCommand prints how many tables the database already has on one endpoint. The restore would replace them.
func tablesCommand(s DBSpec, ep DBEndpoint, credPath string) string {
	port := strconv.Itoa(ep.Port)
	if s.Engine == "postgres" {
		return "PGPASSFILE=" + shellQuote(credPath) + " psql -h " + ep.Host + " -p " + port + " -U " + ep.User + " -d " + s.Database +
			" -Atc " + shellQuote("select count(*) from information_schema.tables where table_schema not in ('pg_catalog','information_schema')")
	}
	return "mysql --defaults-extra-file=" + shellQuote(credPath) + " -h " + ep.Host + " -P " + port + " -u " + ep.User + " -N -e " +
		shellQuote("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='"+s.Database+"'")
}

// connectCommand proves the endpoint answers and the account can log in.
func connectCommand(s DBSpec, ep DBEndpoint, credPath string) string {
	port := strconv.Itoa(ep.Port)
	if s.Engine == "postgres" {
		return "PGPASSFILE=" + shellQuote(credPath) + " psql -h " + ep.Host + " -p " + port + " -U " + ep.User + " -d " + s.Database + " -Atc 'select 1'"
	}
	return "mysql --defaults-extra-file=" + shellQuote(credPath) + " -h " + ep.Host + " -P " + port + " -u " + ep.User + " -N -e 'SELECT 1' " + s.Database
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
	TargetTables    int64    `json:"target_tables"`
	ReplacesTarget  bool     `json:"replaces_target"` // the restore drops and recreates objects in the target database
	Ready           bool     `json:"ready"`
	Problems        []string `json:"problems"`
	Warnings        []string `json:"warnings"` // not blocking: for example a target that already has tables
}

// DBStreamDryRun checks the CLIs, the connections and the sizes without copying anything. The passwords go to temporary
// files that are removed before it returns.
func DBStreamDryRun(ctx context.Context, src, dst Execer, s DBSpec) (DBDryRun, error) {
	if err := s.Validate(); err != nil {
		return DBDryRun{}, err
	}
	out := DBDryRun{Engine: s.Engine, Database: s.Database, ReplacesTarget: true, Problems: []string{}, Warnings: []string{}}
	srcCred, err := newCredFile(src, credentialFor(s, s.Source))
	if err != nil {
		return out, fmt.Errorf("source: %w", err)
	}
	defer srcCred.remove()
	dstCred, err := newCredFile(dst, credentialFor(s, s.Target))
	if err != nil {
		return out, fmt.Errorf("target: %w", err)
	}
	defer dstCred.remove()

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

	if _, err := check(src, connectCommand(s, s.Source, srcCred.path)); err != nil {
		out.Problems = append(out.Problems, "the source database does not accept the connection: "+err.Error())
	} else {
		out.SourceReachable = true
	}
	if _, err := check(dst, connectCommand(s, s.Target, dstCred.path)); err != nil {
		out.Problems = append(out.Problems, "the target database does not accept the connection: "+err.Error())
	} else {
		out.TargetReachable = true
	}

	if out.SourceReachable {
		if o, err := check(src, sizeCommand(s, s.Source, srcCred.path)); err == nil {
			out.SourceBytes, _ = strconv.ParseInt(o, 10, 64)
		}
	}
	if out.TargetReachable {
		if o, err := check(dst, sizeCommand(s, s.Target, dstCred.path)); err == nil {
			out.TargetBytes, _ = strconv.ParseInt(o, 10, 64)
		}
		if o, err := check(dst, tablesCommand(s, s.Target, dstCred.path)); err == nil {
			out.TargetTables, _ = strconv.ParseInt(o, 10, 64)
			if out.TargetTables > 0 {
				out.Warnings = append(out.Warnings, fmt.Sprintf("the target database already has %d table(s); the restore replaces matching objects", out.TargetTables))
			}
		}
	}
	out.Ready = len(out.Problems) == 0
	return out, ctx.Err()
}

// DBStream copies the database: the dump streams from the source host into the restore on the target host. It runs its
// own dry run first and refuses to start unless that is ready. Errors and progress carry no password.
func DBStream(ctx context.Context, src, dst Execer, s DBSpec, progress func(n int64)) (int64, error) {
	if err := s.Validate(); err != nil {
		return 0, err
	}
	dr, err := DBStreamDryRun(ctx, src, dst, s)
	if err != nil {
		return 0, err
	}
	if !dr.Ready {
		return 0, fmt.Errorf("the dry run found problems: %s", strings.Join(dr.Problems, "; "))
	}
	srcCred, err := newCredFile(src, credentialFor(s, s.Source))
	if err != nil {
		return 0, err
	}
	defer srcCred.remove()
	dstCred, err := newCredFile(dst, credentialFor(s, s.Target))
	if err != nil {
		return 0, err
	}
	defer dstCred.remove()

	n, err := Stream(ctx, src, dst, DumpCommand(s, srcCred.path), RestoreCommand(s, dstCred.path), progress)
	if err != nil {
		return n, errors.New(scrubSecrets(err.Error(), s.Source.Password, s.Target.Password))
	}
	return n, nil
}
