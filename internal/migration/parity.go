package migration

// Direct source-vs-target parity (Milestone 2.2). Unlike the drift engine, which judges one host against its own desired
// state, this compares two hosts: what runs on the source must be running on the target, with enough capacity.
// It is pure: the caller builds the snapshots from stored inspection data, so no host is contacted here.

import (
	"fmt"
	"slices"
	"sort"
)

// Severities of a parity finding. Missing, underprovisioned and drift block the parity verdict; the rest inform.
const (
	SevOK               = "ok"
	SevMissing          = "missing"
	SevUnderprovisioned = "underprovisioned"
	SevDrift            = "drift"
	SevVersionDiffers   = "version_differs"
	SevUnknown          = "unknown"
	VerdictParity       = "parity"
	VerdictGaps         = "gaps"
	areaCapacity        = "capacity"
	areaServices        = "services"
	areaPorts           = "ports"
	areaContainers      = "containers"
	areaPackages        = "packages"
	areaVault           = "vault"
)

// ContainerInfo is one container as last inspected. Only running containers count as active.
type ContainerInfo struct {
	Name  string
	Image string
	State string
}

// PackageInfo is one installed package. Manual packages are the ones an operator installed on purpose.
type PackageInfo struct {
	Name    string
	Version string
	Manual  bool
}

// HostSnapshot is everything parity looks at, taken from the latest inspection of one host.
type HostSnapshot struct {
	Name           string
	CPUCores       int
	RAMBytes       int64
	DiskBytes      int64
	ListenPorts    []string // "tcp/443", one per listening socket
	ActiveServices []string // systemd unit names without the .service suffix
	Containers     []ContainerInfo
	Packages       []PackageInfo
	VaultDrift     []string // env targets on this host whose last sync shows drift (checked on the target only)
}

// Finding is one comparison result.
type Finding struct {
	Area     string `json:"area"`
	Subject  string `json:"subject"`
	Severity string `json:"severity"`
	Detail   string `json:"detail"`
}

// Report is the outcome of CompareHostParity. Verdict is VerdictParity only when no blocking finding exists.
type Report struct {
	Verdict  string         `json:"verdict"`
	Findings []Finding      `json:"findings"`
	Counts   map[string]int `json:"counts"`
}

// CompareHostParity compares what the source runs with what the target offers. Findings are sorted by area and subject
// so the same inputs always give the same report.
func CompareHostParity(source, target HostSnapshot) Report {
	var f []Finding
	f = append(f, compareCapacity(source, target)...)
	f = append(f, compareServices(source, target)...)
	f = append(f, comparePorts(source, target)...)
	f = append(f, compareContainers(source, target)...)
	f = append(f, comparePackages(source, target)...)
	f = append(f, compareVault(target)...)

	sort.SliceStable(f, func(i, j int) bool {
		if f[i].Area != f[j].Area {
			return areaRank(f[i].Area) < areaRank(f[j].Area)
		}
		return f[i].Subject < f[j].Subject
	})
	r := Report{Verdict: VerdictParity, Findings: f, Counts: map[string]int{}}
	for _, x := range f {
		r.Counts[x.Severity]++
		if blocking(x.Severity) {
			r.Verdict = VerdictGaps
		}
	}
	if f == nil {
		r.Findings = []Finding{}
	}
	return r
}

func blocking(sev string) bool {
	return sev == SevMissing || sev == SevUnderprovisioned || sev == SevDrift
}

var areaOrder = []string{areaCapacity, areaServices, areaPorts, areaContainers, areaPackages, areaVault}

func areaRank(a string) int { return slices.Index(areaOrder, a) }

func compareCapacity(src, dst HostSnapshot) []Finding {
	var out []Finding
	add := func(subject string, have, need int64, unit string) {
		switch {
		case need == 0:
			out = append(out, Finding{Area: areaCapacity, Subject: subject, Severity: SevUnknown, Detail: "not inspected on the source"})
		case have == 0:
			out = append(out, Finding{Area: areaCapacity, Subject: subject, Severity: SevUnknown, Detail: "not inspected on the target"})
		case have < need:
			out = append(out, Finding{Area: areaCapacity, Subject: subject, Severity: SevUnderprovisioned,
				Detail: fmt.Sprintf("target has %d %s, source has %d", have, unit, need)})
		default:
			out = append(out, Finding{Area: areaCapacity, Subject: subject, Severity: SevOK,
				Detail: fmt.Sprintf("target %d %s, source %d", have, unit, need)})
		}
	}
	add("cpu", int64(dst.CPUCores), int64(src.CPUCores), "cores")
	add("ram", dst.RAMBytes, src.RAMBytes, "bytes")
	add("disk", dst.DiskBytes, src.DiskBytes, "bytes")
	return out
}

func compareServices(src, dst HostSnapshot) []Finding {
	have := toSet(dst.ActiveServices)
	var out []Finding
	for _, s := range uniqueSorted(src.ActiveServices) {
		if have[s] {
			out = append(out, Finding{Area: areaServices, Subject: s, Severity: SevOK, Detail: "active on both"})
		} else {
			out = append(out, Finding{Area: areaServices, Subject: s, Severity: SevMissing, Detail: "active on the source, not active on the target"})
		}
	}
	return out
}

func comparePorts(src, dst HostSnapshot) []Finding {
	have := toSet(dst.ListenPorts)
	var out []Finding
	for _, p := range uniqueSorted(src.ListenPorts) {
		if have[p] {
			out = append(out, Finding{Area: areaPorts, Subject: p, Severity: SevOK, Detail: "listening on both"})
		} else {
			out = append(out, Finding{Area: areaPorts, Subject: p, Severity: SevMissing, Detail: "listening on the source, not on the target"})
		}
	}
	return out
}

func compareContainers(src, dst HostSnapshot) []Finding {
	running := map[string]string{} // name -> state on the target, for every container it has
	for _, c := range dst.Containers {
		running[c.Name] = c.State
	}
	var out []Finding
	for _, c := range src.Containers {
		if c.State != "running" {
			continue
		}
		state, present := running[c.Name]
		switch {
		case state == "running":
			out = append(out, Finding{Area: areaContainers, Subject: c.Name, Severity: SevOK, Detail: "running on both"})
		case present:
			out = append(out, Finding{Area: areaContainers, Subject: c.Name, Severity: SevMissing, Detail: "on the target but " + state})
		default:
			out = append(out, Finding{Area: areaContainers, Subject: c.Name, Severity: SevMissing, Detail: "running on the source, absent on the target"})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Subject < out[j].Subject })
	return out
}

// comparePackages checks the manual packages of the source: each must exist on the target, and version differences
// are reported as warnings rather than blockers, since a patched version may be deliberate.
func comparePackages(src, dst HostSnapshot) []Finding {
	have := map[string]string{}
	for _, p := range dst.Packages {
		have[p.Name] = p.Version
	}
	var out []Finding
	seen := map[string]bool{}
	for _, p := range src.Packages {
		if !p.Manual || seen[p.Name] {
			continue
		}
		seen[p.Name] = true
		v, ok := have[p.Name]
		switch {
		case !ok:
			out = append(out, Finding{Area: areaPackages, Subject: p.Name, Severity: SevMissing, Detail: "manual package " + p.Version + " absent on the target"})
		case v != p.Version:
			out = append(out, Finding{Area: areaPackages, Subject: p.Name, Severity: SevVersionDiffers,
				Detail: fmt.Sprintf("source %s, target %s", p.Version, v)})
		default:
			out = append(out, Finding{Area: areaPackages, Subject: p.Name, Severity: SevOK, Detail: p.Version})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Subject < out[j].Subject })
	return out
}

func compareVault(dst HostSnapshot) []Finding {
	var out []Finding
	for _, path := range uniqueSorted(dst.VaultDrift) {
		out = append(out, Finding{Area: areaVault, Subject: path, Severity: SevDrift, Detail: "env file on the target drifts from the vault"})
	}
	return out
}

func toSet(xs []string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func uniqueSorted(xs []string) []string {
	seen := toSet(xs)
	out := make([]string, 0, len(seen))
	for x := range seen {
		out = append(out, x)
	}
	sort.Strings(out)
	return out
}
