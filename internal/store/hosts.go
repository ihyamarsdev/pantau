package store

// Host inventory: the host row, its columns, and the CRUD operations.

import (
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

type Host struct {
	ID                 int64      `json:"id"`
	Name               string     `json:"name"`
	Host               string     `json:"host"`
	Port               int        `json:"port"`
	User               string     `json:"user"`
	CustomKey          string     `json:"custom_key,omitempty"` // secret: API handlers must blank it (redactHost); only System Snapshot serializes it
	HasCustomKey       bool       `json:"has_custom_key"`
	KeyID              int64      `json:"key_id"`
	Status             string     `json:"status"` // healthy, degraded, down, unknown
	OSInfo             string     `json:"os_info"`
	Kernel             string     `json:"kernel"`
	Uptime             string     `json:"uptime"`
	CPULoad            string     `json:"cpu_load"`
	RAMUsedBytes       int64      `json:"ram_used_bytes"`
	RAMTotalBytes      int64      `json:"ram_total_bytes"`
	DiskUsedBytes      int64      `json:"disk_used_bytes"`
	DiskTotalBytes     int64      `json:"disk_total_bytes"`
	CPUCores           int        `json:"cpu_cores"`
	HardwareModel      string     `json:"hardware_model"`
	SwapUsedBytes      int64      `json:"swap_used_bytes"`
	SwapTotalBytes     int64      `json:"swap_total_bytes"`
	LifecycleScore     int        `json:"lifecycle_score"`
	LifecycleNotes     string     `json:"lifecycle_notes"`
	LifecycleBreakdown string     `json:"lifecycle_breakdown"`
	LastInspected      *time.Time `json:"last_inspected"`
	CreatedAt          time.Time  `json:"created_at"`

	// Network & Security Observability
	NetRxBytes    int64 `json:"net_rx_bytes"`
	NetTxBytes    int64 `json:"net_tx_bytes"`
	NetRxSpeedBps int64 `json:"net_rx_speed_bps"`
	NetTxSpeedBps int64 `json:"net_tx_speed_bps"`

	// Disk I/O Observability
	DiskReadBytes     int64 `json:"disk_read_bytes"`
	DiskWriteBytes    int64 `json:"disk_write_bytes"`
	DiskReadSpeedBps  int64 `json:"disk_read_speed_bps"`
	DiskWriteSpeedBps int64 `json:"disk_write_speed_bps"`

	InternetOnline    bool    `json:"internet_online"`
	InternetLatencyMs int64   `json:"internet_latency_ms"`
	PublicIP          string  `json:"public_ip"`
	PrivateIPs        string  `json:"private_ips"` // JSON serialized array of private IPv4 addresses, primary first
	ActiveConnCount   int     `json:"active_conn_count"`
	FailedLoginsCount int     `json:"failed_logins_count"`
	TopConnections    string  `json:"top_connections"` // JSON serialized array of TopConn
	ListeningPorts    string  `json:"listening_ports"` // JSON serialized array of ListeningPort
	Notes             string  `json:"notes"`
	SortOrder         int     `json:"sort_order"`
	GroupName         string  `json:"group_name"`
	LastDurationMs    int64   `json:"last_duration_ms"`
	CommissionDate    string  `json:"commission_date"`    // YYYY-MM-DD manual override for New Old Stock
	BIOSDate          string  `json:"bios_date"`          // Raw motherboard BIOS release date telemetry
	OSInstallEpoch    int64   `json:"os_install_epoch"`   // Unix epoch of OS deployment for VM age tracking
	TopCPUProcesses   string  `json:"top_cpu_processes"`  // JSON serialized []ProcessInfo
	TopRAMProcesses   string  `json:"top_ram_processes"`  // JSON serialized []ProcessInfo
	TopSwapProcesses  string  `json:"top_swap_processes"` // JSON serialized []ProcessInfo
	KubeClusterID     string  `json:"kube_cluster_id,omitempty"`
	KubeMode          string  `json:"kube_mode"`
	NetworkID         int64   `json:"network_id"` // VPN Network (0 = direct)
	GeoLat            float64 `json:"geo_lat"`
	GeoLon            float64 `json:"geo_lon"`
	GeoRegion         string  `json:"geo_region"`
	GeoLabel          string  `json:"geo_label"`
	OSProfile         string  `json:"os_profile"` // JSON serialized OSCapabilityProfile
	// AllowLegacySSH opts this host into legacy SSH algorithms (3DES/CBC, SHA-1 KEX, ssh-dss) for CentOS 5/6-era servers.
	AllowLegacySSH bool `json:"allow_legacy_ssh"`
	// SSHAgent authenticates with the key whose SHA256 fingerprint is SSHAgentFingerprint from the local ssh-agent
	// ($SSH_AUTH_SOCK). It replaces the Library, Custom and Global keys; a dead agent never falls back to them.
	SSHAgent            bool   `json:"ssh_agent"`
	SSHAgentFingerprint string `json:"ssh_agent_fingerprint"`
	// JumpHostID names the bastion this Host is reached through (ProxyJump); 0 means a direct connection.
	JumpHostID int64 `json:"jump_host_id"`
	// MissingCloudAccount is computed on read: the linked cloud account no longer exists. It is never stored.
	MissingCloudAccount bool `json:"missing_cloud_account,omitempty"`
	// Location: where the Host runs. CloudAccountID points at a tf_cloud_accounts row and never copies its secrets,
	// so rotating the account's credentials applies to every Host linked to it.
	Provider       string `json:"provider"`
	Region         string `json:"region"`
	CloudAccountID int64  `json:"cloud_account_id"`
	InstanceID     string `json:"instance_id"`
	Environment    string `json:"environment"`
}

// HostProviders lists the values Host.Provider accepts. "on-prem" is also the default for Hosts stored before the column existed.
var HostProviders = []string{"on-prem", "gcp", "aws", "azure", "digitalocean", "hetzner", "other"}

// NormalizeLocation fills the default provider and trims the free-text fields, so the column never holds an empty provider.
func (h *Host) NormalizeLocation() {
	h.Provider = strings.ToLower(strings.TrimSpace(h.Provider))
	if h.Provider == "" {
		h.Provider = "on-prem"
	}
	h.Region = strings.TrimSpace(h.Region)
	h.InstanceID = strings.TrimSpace(h.InstanceID)
	h.Environment = strings.ToLower(strings.TrimSpace(h.Environment))
}

// normalizeAuth keeps one credential source per Host: the agent excludes stored keys, and a fingerprint
// only means something while the agent is the source.
func (h *Host) normalizeAuth() {
	if h.SSHAgent {
		h.KeyID = 0
		h.CustomKey = ""
		h.SSHAgentFingerprint = strings.TrimSpace(h.SSHAgentFingerprint)
	} else {
		h.SSHAgentFingerprint = ""
	}
	if h.KeyID > 0 {
		h.CustomKey = ""
	}
}

// OSCapabilityProfile stores structured OS and toolchain capabilities detected during inspection.
type OSCapabilityProfile struct {
	OSFamily        string `json:"os_family"`
	Distro          string `json:"distro"`
	InitSystem      string `json:"init_system"`
	PkgManager      string `json:"pkg_manager"`
	ShellFlavor     string `json:"shell_flavor"`
	HasSudoNopasswd bool   `json:"has_sudo_nopasswd"`
}

// CapabilityProfile decodes the host's stored OS capability profile JSON.
func (h *Host) CapabilityProfile() (OSCapabilityProfile, bool) {
	if h == nil || strings.TrimSpace(h.OSProfile) == "" {
		return OSCapabilityProfile{}, false
	}
	var p OSCapabilityProfile
	if err := json.Unmarshal([]byte(h.OSProfile), &p); err != nil {
		return OSCapabilityProfile{}, false
	}
	return p, true
}

// PrivateIPList returns the host's stored private IPv4 addresses, primary first.
func (h *Host) PrivateIPList() []string {
	var ips []string
	_ = json.Unmarshal([]byte(h.PrivateIPs), &ips)
	return ips
}

type ProcessInfo struct {
	PID       int     `json:"pid"`
	User      string  `json:"user"`
	CPU       float64 `json:"cpu"`
	MEM       float64 `json:"mem"`
	RSSBytes  int64   `json:"rss_bytes"`
	SwapBytes int64   `json:"swap_bytes,omitempty"`
	Command   string  `json:"command"`
}

type TopConn struct {
	RemoteIP string `json:"remote_ip"`
	Port     string `json:"port"`
	Count    int    `json:"count"`
}

type ListeningPort struct {
	Proto   string `json:"proto"`
	Port    string `json:"port"`
	Address string `json:"address"`
	Public  bool   `json:"public"`
	Process string `json:"process"`
	// ProcessSource says where Process came from: "process" (owner seen via ss/netstat/lsof) or
	// "port_hint" (owner not visible; name guessed from the well-known port number). Empty when unknown.
	ProcessSource string `json:"process_source"`
	Risk          string `json:"risk"` // "low", "high"
}

const hostSelectCols = `SELECT id, name, host, port, user, COALESCE(custom_key,''), COALESCE(key_id, 0), status, os_info, kernel, uptime, cpu_load, ram_used_bytes, ram_total_bytes, disk_used_bytes, disk_total_bytes, lifecycle_score, lifecycle_notes, COALESCE(lifecycle_breakdown, '[]'), last_inspected, created_at,
	COALESCE(net_rx_bytes, 0), COALESCE(net_tx_bytes, 0), COALESCE(net_rx_speed_bps, 0), COALESCE(net_tx_speed_bps, 0),
	COALESCE(disk_read_bytes, 0), COALESCE(disk_write_bytes, 0), COALESCE(disk_read_speed_bps, 0), COALESCE(disk_write_speed_bps, 0),
	COALESCE(internet_online, 0), COALESCE(internet_latency_ms, 0), COALESCE(public_ip, ''), COALESCE(private_ips, ''), COALESCE(active_conn_count, 0),
	COALESCE(failed_logins_count, 0), COALESCE(top_connections, ''), COALESCE(listening_ports, ''),
	COALESCE(notes, ''), COALESCE(sort_order, 0), COALESCE(group_name, ''),
	COALESCE(cpu_cores, 1), COALESCE(hardware_model, ''), COALESCE(swap_used_bytes, 0), COALESCE(swap_total_bytes, 0),
	COALESCE(last_duration_ms, 0), COALESCE(commission_date, ''), COALESCE(bios_date, ''), COALESCE(os_install_epoch, 0),
	COALESCE(top_cpu_processes, ''), COALESCE(top_ram_processes, ''), COALESCE(top_swap_processes, ''),
	COALESCE(kube_cluster_id, ''), COALESCE(kube_mode, 'full'), COALESCE(network_id, 0),
	COALESCE(geo_lat, 0), COALESCE(geo_lon, 0), COALESCE(geo_region, ''), COALESCE(geo_label, ''),
	COALESCE(os_profile, ''), COALESCE(allow_legacy_ssh, 0), COALESCE(ssh_agent, 0), COALESCE(ssh_agent_fingerprint, ''), COALESCE(jump_host_id, 0),
	COALESCE(provider, 'on-prem'), COALESCE(region, ''), COALESCE(cloud_account_id, 0), COALESCE(instance_id, ''), COALESCE(environment, '')
	FROM hosts `

func scanHost(s rowScanner) (*Host, error) {
	var h Host
	var inspected sql.NullTime
	var online, legacy, agent int
	var jump sql.NullInt64
	err := s.Scan(&h.ID, &h.Name, &h.Host, &h.Port, &h.User, &h.CustomKey, &h.KeyID, &h.Status, &h.OSInfo, &h.Kernel, &h.Uptime, &h.CPULoad, &h.RAMUsedBytes, &h.RAMTotalBytes, &h.DiskUsedBytes, &h.DiskTotalBytes, &h.LifecycleScore, &h.LifecycleNotes, &h.LifecycleBreakdown, &inspected, &h.CreatedAt,
		&h.NetRxBytes, &h.NetTxBytes, &h.NetRxSpeedBps, &h.NetTxSpeedBps,
		&h.DiskReadBytes, &h.DiskWriteBytes, &h.DiskReadSpeedBps, &h.DiskWriteSpeedBps,
		&online, &h.InternetLatencyMs, &h.PublicIP, &h.PrivateIPs, &h.ActiveConnCount,
		&h.FailedLoginsCount, &h.TopConnections, &h.ListeningPorts,
		&h.Notes, &h.SortOrder, &h.GroupName,
		&h.CPUCores, &h.HardwareModel, &h.SwapUsedBytes, &h.SwapTotalBytes,
		&h.LastDurationMs, &h.CommissionDate, &h.BIOSDate, &h.OSInstallEpoch,
		&h.TopCPUProcesses, &h.TopRAMProcesses, &h.TopSwapProcesses,
		&h.KubeClusterID, &h.KubeMode, &h.NetworkID,
		&h.GeoLat, &h.GeoLon, &h.GeoRegion, &h.GeoLabel,
		&h.OSProfile, &legacy, &agent, &h.SSHAgentFingerprint, &jump,
		&h.Provider, &h.Region, &h.CloudAccountID, &h.InstanceID, &h.Environment)
	if err != nil {
		return nil, err
	}
	h.JumpHostID = jump.Int64
	h.InternetOnline = online == 1
	h.AllowLegacySSH = legacy == 1
	h.SSHAgent = agent == 1
	if inspected.Valid {
		h.LastInspected = &inspected.Time
	}
	if h.KubeMode == "" {
		h.KubeMode = "full"
	}
	h.HasCustomKey = strings.TrimSpace(h.CustomKey) != ""
	return &h, nil
}

// Host operations
func (d *DB) ListHosts() ([]Host, error) {
	rows, err := d.Query(hostSelectCols + `ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []Host
	for rows.Next() {
		h, err := scanHost(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return list, nil
}

// CountHosts avoids loading every host row when only the total is needed.
func (d *DB) CountHosts() (int, error) {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM hosts`).Scan(&n)
	return n, err
}

func (d *DB) GetHost(id int64) (*Host, error) {
	h, err := scanHost(d.QueryRow(hostSelectCols+`WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return h, nil
}

func (d *DB) CreateHost(h *Host) (int64, error) {
	h.normalizeAuth()
	h.NormalizeLocation()
	if err := d.ValidateJumpHost(0, h.JumpHostID); err != nil {
		return 0, err
	}
	if h.KubeMode == "" {
		h.KubeMode = "full"
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if h.GroupName, err = hostGroupSpelling(tx, h.GroupName, 0); err != nil {
		return 0, err
	}
	var maxOrder int
	_ = tx.QueryRow(`SELECT COALESCE(MAX(sort_order), 0) FROM hosts`).Scan(&maxOrder)
	res, err := tx.Exec(`INSERT INTO hosts (name, host, port, user, custom_key, key_id, status, notes, sort_order, group_name, commission_date, bios_date, kube_cluster_id, kube_mode, network_id, geo_lat, geo_lon, geo_region, geo_label, allow_legacy_ssh, ssh_agent, ssh_agent_fingerprint, jump_host_id, provider, region, cloud_account_id, instance_id, environment) VALUES (?, ?, ?, ?, ?, ?, 'unknown', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, h.Name, h.Host, h.Port, h.User, h.CustomKey, h.KeyID, h.Notes, maxOrder+1, h.GroupName, h.CommissionDate, h.BIOSDate, h.KubeClusterID, h.KubeMode, h.NetworkID, h.GeoLat, h.GeoLon, h.GeoRegion, h.GeoLabel, boolInt(h.AllowLegacySSH), boolInt(h.SSHAgent), h.SSHAgentFingerprint, h.JumpHostID, h.Provider, h.Region, h.CloudAccountID, h.InstanceID, h.Environment)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

func (d *DB) UpdateHost(h *Host) error {
	h.normalizeAuth()
	h.NormalizeLocation()
	if err := d.ValidateJumpHost(h.ID, h.JumpHostID); err != nil {
		return err
	}
	if h.KubeMode == "" {
		h.KubeMode = "full"
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if h.GroupName, err = hostGroupSpelling(tx, h.GroupName, h.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE hosts SET name=?, host=?, port=?, user=?, custom_key=?, key_id=?, notes=?, group_name=?, commission_date=?, kube_mode=?, network_id=?, geo_lat=?, geo_lon=?, geo_region=?, geo_label=?, allow_legacy_ssh=?, ssh_agent=?, ssh_agent_fingerprint=?, jump_host_id=?, provider=?, region=?, cloud_account_id=?, instance_id=?, environment=? WHERE id=?`, h.Name, h.Host, h.Port, h.User, h.CustomKey, h.KeyID, h.Notes, h.GroupName, h.CommissionDate, h.KubeMode, h.NetworkID, h.GeoLat, h.GeoLon, h.GeoRegion, h.GeoLabel, boolInt(h.AllowLegacySSH), boolInt(h.SSHAgent), h.SSHAgentFingerprint, h.JumpHostID, h.Provider, h.Region, h.CloudAccountID, h.InstanceID, h.Environment, h.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) SetHostKubeClusterID(id int64, clusterID string) error {
	_, err := d.Exec(`UPDATE hosts SET kube_cluster_id=? WHERE id=?`, clusterID, id)
	return err
}

// UpdateHostGeo sets the manual geo-coordinate override for an air-gapped or
// private-IP host. Zero lat/lon with an empty label clears the override.
func (d *DB) UpdateHostGeo(id int64, lat, lon float64, region, label string) error {
	_, err := d.Exec(`UPDATE hosts SET geo_lat=?, geo_lon=?, geo_region=?, geo_label=? WHERE id=?`, lat, lon, region, label, id)
	return err
}

func (d *DB) UpdateHostNotes(id int64, notes string) error {
	_, err := d.Exec(`UPDATE hosts SET notes=? WHERE id=?`, notes, id)
	return err
}

func (d *DB) UpdateHostLifecycle(id int64, score int, notes string, breakdown string) error {
	_, err := d.Exec(`UPDATE hosts SET lifecycle_score=?, lifecycle_notes=?, lifecycle_breakdown=? WHERE id=?`, score, notes, breakdown, id)
	return err
}

func (d *DB) ReorderHosts(orderedIDs []int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`UPDATE hosts SET sort_order=? WHERE id=?`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for i, id := range orderedIDs {
		if _, err := stmt.Exec(i+1, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) DeleteHost(id int64) error {
	_, err := d.Exec(`DELETE FROM hosts WHERE id=?`, id)
	return err
}

func (d *DB) UpdateHostInspection(h *Host) error {
	now := time.Now()
	onlineInt := 0
	if h.InternetOnline {
		onlineInt = 1
	}
	_, err := d.Exec(`UPDATE hosts SET status=?, os_info=?, kernel=?, uptime=?, cpu_load=?, ram_used_bytes=?, ram_total_bytes=?, disk_used_bytes=?, disk_total_bytes=?, lifecycle_score=?, lifecycle_notes=?, lifecycle_breakdown=?, last_inspected=?, net_rx_bytes=?, net_tx_bytes=?, net_rx_speed_bps=?, net_tx_speed_bps=?, disk_read_bytes=?, disk_write_bytes=?, disk_read_speed_bps=?, disk_write_speed_bps=?, internet_online=?, internet_latency_ms=?, public_ip=?, private_ips=?, active_conn_count=?, failed_logins_count=?, top_connections=?, listening_ports=?, cpu_cores=?, hardware_model=?, swap_used_bytes=?, swap_total_bytes=?, last_duration_ms=?, bios_date=?, os_install_epoch=?, top_cpu_processes=?, top_ram_processes=?, top_swap_processes=?, os_profile=? WHERE id=?`,
		h.Status, h.OSInfo, h.Kernel, h.Uptime, h.CPULoad, h.RAMUsedBytes, h.RAMTotalBytes, h.DiskUsedBytes, h.DiskTotalBytes, h.LifecycleScore, h.LifecycleNotes, h.LifecycleBreakdown, now,
		h.NetRxBytes, h.NetTxBytes, h.NetRxSpeedBps, h.NetTxSpeedBps,
		h.DiskReadBytes, h.DiskWriteBytes, h.DiskReadSpeedBps, h.DiskWriteSpeedBps,
		onlineInt, h.InternetLatencyMs, h.PublicIP, h.PrivateIPs, h.ActiveConnCount, h.FailedLoginsCount, h.TopConnections, h.ListeningPorts,
		h.CPUCores, h.HardwareModel, h.SwapUsedBytes, h.SwapTotalBytes, h.LastDurationMs, h.BIOSDate, h.OSInstallEpoch,
		h.TopCPUProcesses, h.TopRAMProcesses, h.TopSwapProcesses, h.OSProfile,
		h.ID)
	return err
}
