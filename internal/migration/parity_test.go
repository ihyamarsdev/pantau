package migration

import (
	"reflect"
	"testing"
)

// base is a healthy source host. Each case changes the target from it, so only the difference under test shows.
func base() HostSnapshot {
	return HostSnapshot{
		Name: "gce-api", CPUCores: 4, RAMBytes: 8 << 30, DiskBytes: 50 << 30,
		ListenPorts:    []string{"tcp/22", "tcp/443"},
		ActiveServices: []string{"nginx", "postgresql"},
		Containers:     []ContainerInfo{{Name: "worker", Image: "app:1", State: "running"}},
		Packages:       []PackageInfo{{Name: "nginx", Version: "1.24.0", Manual: true}, {Name: "libc6", Version: "2.39", Manual: false}},
	}
}

func withTarget(f func(h *HostSnapshot)) HostSnapshot {
	h := base()
	h.Name = "ec2-api"
	f(&h)
	return h
}

func findingFor(r Report, area, subject string) (Finding, bool) {
	for _, f := range r.Findings {
		if f.Area == area && f.Subject == subject {
			return f, true
		}
	}
	return Finding{}, false
}

func TestCompareHostParity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		target      HostSnapshot
		wantVerdict string
		// wantFinding is checked when non-empty: area/subject must carry the severity.
		area, subject, severity string
	}{
		{
			name:        "identical capacity, services, ports and containers is parity",
			target:      withTarget(func(h *HostSnapshot) {}),
			wantVerdict: VerdictParity,
		},
		{
			name:        "a larger target still counts as parity",
			target:      withTarget(func(h *HostSnapshot) { h.CPUCores, h.RAMBytes = 8, 16<<30 }),
			wantVerdict: VerdictParity,
			area:        areaCapacity, subject: "cpu", severity: SevOK,
		},
		{
			name:        "fewer cores on the target is underprovisioned",
			target:      withTarget(func(h *HostSnapshot) { h.CPUCores = 2 }),
			wantVerdict: VerdictGaps,
			area:        areaCapacity, subject: "cpu", severity: SevUnderprovisioned,
		},
		{
			name:        "less RAM on the target is underprovisioned",
			target:      withTarget(func(h *HostSnapshot) { h.RAMBytes = 4 << 30 }),
			wantVerdict: VerdictGaps,
			area:        areaCapacity, subject: "ram", severity: SevUnderprovisioned,
		},
		{
			name:        "a smaller root disk is underprovisioned",
			target:      withTarget(func(h *HostSnapshot) { h.DiskBytes = 20 << 30 }),
			wantVerdict: VerdictGaps,
			area:        areaCapacity, subject: "disk", severity: SevUnderprovisioned,
		},
		{
			name:        "a target that was never inspected is unknown and does not block",
			target:      withTarget(func(h *HostSnapshot) { h.CPUCores = 0 }),
			wantVerdict: VerdictParity,
			area:        areaCapacity, subject: "cpu", severity: SevUnknown,
		},
		{
			name:        "a service active on the source but not on the target is missing",
			target:      withTarget(func(h *HostSnapshot) { h.ActiveServices = []string{"nginx"} }),
			wantVerdict: VerdictGaps,
			area:        areaServices, subject: "postgresql", severity: SevMissing,
		},
		{
			name:        "an extra service on the target does not count against parity",
			target:      withTarget(func(h *HostSnapshot) { h.ActiveServices = []string{"nginx", "postgresql", "redis"} }),
			wantVerdict: VerdictParity,
		},
		{
			name:        "a port listening on the source but not on the target is missing",
			target:      withTarget(func(h *HostSnapshot) { h.ListenPorts = []string{"tcp/22"} }),
			wantVerdict: VerdictGaps,
			area:        areaPorts, subject: "tcp/443", severity: SevMissing,
		},
		{
			name: "a running container present on the target but stopped is missing",
			target: withTarget(func(h *HostSnapshot) {
				h.Containers = []ContainerInfo{{Name: "worker", State: "exited"}}
			}),
			wantVerdict: VerdictGaps,
			area:        areaContainers, subject: "worker", severity: SevMissing,
		},
		{
			name:        "a running container absent on the target is missing",
			target:      withTarget(func(h *HostSnapshot) { h.Containers = nil }),
			wantVerdict: VerdictGaps,
			area:        areaContainers, subject: "worker", severity: SevMissing,
		},
		{
			name:        "a manual package missing on the target is missing",
			target:      withTarget(func(h *HostSnapshot) { h.Packages = []PackageInfo{{Name: "libc6", Version: "2.39"}} }),
			wantVerdict: VerdictGaps,
			area:        areaPackages, subject: "nginx", severity: SevMissing,
		},
		{
			name:        "a different version of a manual package is a warning, not a blocker",
			target:      withTarget(func(h *HostSnapshot) { h.Packages = []PackageInfo{{Name: "nginx", Version: "1.26.1", Manual: true}} }),
			wantVerdict: VerdictParity,
			area:        areaPackages, subject: "nginx", severity: SevVersionDiffers,
		},
		{
			name:        "a non-manual package missing on the target is ignored",
			target:      withTarget(func(h *HostSnapshot) { h.Packages = []PackageInfo{{Name: "nginx", Version: "1.24.0", Manual: true}} }),
			wantVerdict: VerdictParity,
		},
		{
			name:        "an env file drifting from the vault on the target blocks parity",
			target:      withTarget(func(h *HostSnapshot) { h.VaultDrift = []string{"/srv/app/.env"} }),
			wantVerdict: VerdictGaps,
			area:        areaVault, subject: "/srv/app/.env", severity: SevDrift,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := CompareHostParity(base(), tt.target)
			if r.Verdict != tt.wantVerdict {
				t.Fatalf("verdict = %s, want %s; findings %+v", r.Verdict, tt.wantVerdict, r.Findings)
			}
			if tt.severity != "" {
				f, ok := findingFor(r, tt.area, tt.subject)
				if !ok || f.Severity != tt.severity {
					t.Fatalf("%s/%s = %+v (found %v), want severity %s", tt.area, tt.subject, f, ok, tt.severity)
				}
			}
		})
	}
}

func TestCompareHostParityDetailsAndOrder(t *testing.T) {
	t.Parallel()
	target := withTarget(func(h *HostSnapshot) {
		h.CPUCores = 1
		h.ActiveServices = nil
		h.ListenPorts = nil
		h.Containers = nil
		h.VaultDrift = []string{"/b.env", "/a.env"}
	})
	r := CompareHostParity(base(), target)

	if got, want := r.Counts[SevMissing], 5; got != want { // nginx, postgresql, tcp/22, tcp/443, worker
		t.Fatalf("missing count = %d, want %d: %+v", got, want, r.Counts)
	}
	if r.Counts[SevDrift] != 2 || r.Counts[SevUnderprovisioned] != 1 {
		t.Fatalf("counts = %+v", r.Counts)
	}
	// Areas come in the fixed order, and drift paths are sorted within their area.
	var areas []string
	for _, f := range r.Findings {
		if len(areas) == 0 || areas[len(areas)-1] != f.Area {
			areas = append(areas, f.Area)
		}
	}
	if !reflect.DeepEqual(areas, []string{areaCapacity, areaServices, areaPorts, areaContainers, areaPackages, areaVault}) {
		t.Fatalf("area order = %v", areas)
	}
	if f := r.Findings[len(r.Findings)-2]; f.Subject != "/a.env" {
		t.Fatalf("drift paths not sorted: %+v", r.Findings)
	}

	again := CompareHostParity(base(), target)
	if !reflect.DeepEqual(r, again) {
		t.Fatal("the same inputs must give the same report")
	}
}

// A container stopped on the source was never running there, so the target owes nothing for it.
func TestStoppedSourceContainerIsIgnored(t *testing.T) {
	t.Parallel()
	src := base()
	src.Containers = []ContainerInfo{{Name: "cron-job", State: "exited"}}
	target := base()
	target.Containers = nil
	if r := CompareHostParity(src, target); r.Verdict != VerdictParity {
		t.Fatalf("verdict = %s, want parity: %+v", r.Verdict, r.Findings)
	}
}

// A report with nothing to say still has empty slices, not nils, so the JSON is stable.
func TestCompareHostParityEmptyHosts(t *testing.T) {
	t.Parallel()
	r := CompareHostParity(HostSnapshot{}, HostSnapshot{})
	if r.Verdict != VerdictParity {
		t.Fatalf("verdict = %s", r.Verdict)
	}
	if r.Findings == nil {
		t.Fatal("findings must be a non-nil slice")
	}
}
