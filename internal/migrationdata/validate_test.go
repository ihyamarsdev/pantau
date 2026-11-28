package migrationdata

import "testing"

// Every metacharacter a shell or docker would act on must be refused before it reaches a command line.
func TestValidatorsRefuseInjection(t *testing.T) {
	t.Parallel()
	hostile := []string{
		"app; rm -rf /", "app$(id)", "app`id`", "app|nc evil 9", "app&&reboot", "a b", "a\nb", "a'b", `a"b`, "-rf", "../etc",
	}
	validators := map[string]func(string) error{
		"db name": ValidDBName,
		"volume":  ValidVolume,
		"image":   ValidImage,
		"host":    ValidHost,
		"user":    ValidUser,
		"bucket":  ValidBucket,
		"prefix":  ValidPrefix,
	}
	for name, v := range validators {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, s := range hostile {
				if err := v(s); err == nil {
					t.Fatalf("%s accepted hostile value %q", name, s)
				}
			}
		})
	}
}

func TestEmptyValueRefusedExceptPrefix(t *testing.T) {
	t.Parallel()
	for name, err := range map[string]error{
		"db name": ValidDBName(""), "volume": ValidVolume(""), "image": ValidImage(""),
		"host": ValidHost(""), "user": ValidUser(""), "bucket": ValidBucket(""),
	} {
		if err == nil {
			t.Fatalf("%s accepted an empty value", name)
		}
	}
	if err := ValidPrefix(""); err != nil {
		t.Fatalf("the empty prefix means the whole bucket and must be allowed: %v", err)
	}
}

func TestSlashRefusedWhereItIsNotAPath(t *testing.T) {
	t.Parallel()
	if ValidVolume("a/b") == nil || ValidDBName("a/b") == nil || ValidHost("a/b") == nil || ValidUser("a/b") == nil {
		t.Fatal("a slash must not pass for a volume, database, host or user")
	}
}

func TestValidatorsAcceptNormalNames(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
	}{
		{name: "db name", err: ValidDBName("app_prod")},
		{name: "volume", err: ValidVolume("pg_data-2")},
		{name: "image tag", err: ValidImage("alpine:3.20")},
		{name: "image registry", err: ValidImage("ghcr.io/org/tool:1.2")},
		{name: "host", err: ValidHost("10.0.0.5")},
		{name: "host name", err: ValidHost("db-1.internal")},
		{name: "user", err: ValidUser("app_user")},
		{name: "bucket", err: ValidBucket("pantau-backups-2026")},
		{name: "prefix", err: ValidPrefix("exports/2026/")},
		{name: "empty prefix means the whole bucket", err: ValidPrefix("")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.err != nil {
				t.Fatalf("rejected: %v", tt.err)
			}
		})
	}
}

func TestValidPrefixRefusesDotSegments(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"a/../b", "./a", "/abs/path", "-flag/x", "a/./b"} {
		if err := ValidPrefix(p); err == nil {
			t.Fatalf("prefix %q must be refused", p)
		}
	}
}

func TestValidPortAndPassword(t *testing.T) {
	t.Parallel()
	if ValidPort(0) == nil || ValidPort(65536) == nil || ValidPort(5432) != nil {
		t.Fatal("port range check is wrong")
	}
	if ValidPassword("") == nil || ValidPassword("line\nbreak") == nil || ValidPassword("s3cr3t!'\"$") != nil {
		t.Fatal("password shape check is wrong")
	}
}
