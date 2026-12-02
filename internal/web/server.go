package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/bcrypt"

	"pantau/internal/ansible"
	"pantau/internal/cloudflare"
	"pantau/internal/cloudinv"
	"pantau/internal/dockerhub"
	"pantau/internal/globe"
	"pantau/internal/inspector"
	"pantau/internal/logger"
	"pantau/internal/netdiag"
	"pantau/internal/notify"
	"pantau/internal/osv"
	"pantau/internal/snapshot"
	"pantau/internal/sshrunner"
	"pantau/internal/store"
	"pantau/internal/teleport"
	"pantau/internal/transfer"
	"pantau/internal/updater"
	"pantau/internal/vpnnet"
	"pantau/internal/vulnintel"
)

var validContainerNameRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		u, err := url.Parse(origin)
		if err != nil {
			return false
		}
		return strings.EqualFold(u.Host, r.Host)
	},
}

type temp2FAChallenge struct {
	expiry   time.Time
	attempts int
}

type pending2FASetupData struct {
	secret        string
	recoveryCodes []string
	hashedCodes   []string
	createdAt     time.Time
}

type Server struct {
	db                *store.DB
	inspector         *inspector.Inspector
	readPatchFileFn   func(hostID int64, target string) (string, error) // test seam; nil reads the host over SSH
	dispatcher        *notify.Dispatcher
	provisioner       sshrunner.KeyProvisioner
	transferMgr       *transfer.Manager
	cloudVMs          cloudVMCache     // VM discovery results per account and region, 30s TTL (handlers_cloud_discovery.go)
	cloudVMClient     *cloudinv.Client // test seam; nil uses the public provider endpoints
	snapshotMgr       *snapshot.Manager
	updaterMgr        *updater.Manager
	netdiagService    *netdiag.Service
	mux               *http.ServeMux
	sessions          sync.Map // token -> expiry
	temp2FAChallenges sync.Map // tempToken -> *temp2FAChallenge
	pending2FASetup   sync.Map // sessionToken -> *pending2FASetupData
	htmlContent       []byte
	htmlContentGz     []byte
	htmlETag          string
	docsFS            fs.FS
	docsCache         map[string][]byte // preloaded embedded docs, keyed by "name_lang"; immutable after SetDocsFS
	tunnelRunners     sync.Map          // hostID -> *tunnelRunnerEntry
	tunnelPort        int               // dedicated loopback port for the tunnel origin (0 = disabled)
	portFwd           *portForwardManager
	// teleportMgr runs tsh for the Teleport API. Nil until SetTeleportDataDir.
	teleportMgr *teleport.Manager
	// teleportLoginDone is a test seam: it runs when a Teleport login WebSocket finishes. Nil in production.
	teleportLoginDone func(profileID int64)
	teleportCBMu      sync.Mutex
	teleportCBPorts   map[int]struct{}
	teleportCBPaths   map[string]int
	mcpForced         bool
	inspectAllMu      sync.Mutex
	loginScanMu       sync.Mutex
	dbBackupActive    sync.Map
	inspectAllActive  bool
	lastInspectAll    time.Time
	cfClient          func(token string) *cloudflare.Client
	hub               *dockerhub.Client
	vuln              *vulnintel.Client
	osv               *osv.Client
	galaxy            *ansible.GalaxyClient
	agent             agentState
	briefing          *inspector.BriefingService
	ansibleRun        func(ctx context.Context, spec ansible.RunSpec, log io.Writer) (int, error)
	ansibleAvail      func() (string, string, error)
	ansibleSync       func(ctx context.Context, g ansible.GitSource) (*ansible.GitSyncResult, error)
	ansibleMgr        *AnsibleRunManager
	ansibleLibDir     string // shared role/collection library; "" disables it
	ansibleAdhocMgr   *AnsibleAdhocManager
	adhocRunner       func(ctx context.Context, spec ansible.AdhocSpec, log io.Writer) (int, error)
	factsGather       func(ctx context.Context, t ansible.Target, cfg, libDir string, log io.Writer) (map[string]any, error)
	vpnMgr            *vpnnet.Manager
	tfMgr             *TerraformRunManager
	gitEditTree       func(ctx context.Context, g ansible.GitSource) (*ansible.RepoTree, error)
	gitEditFile       func(ctx context.Context, g ansible.GitSource, path string) (string, string, error)
	gitEditCommit     func(ctx context.Context, g ansible.GitSource, spec ansible.CommitSpec) (*ansible.CommitResult, error)
	notesDir          string // Pantau data directory: default notes vault is <data>/notes
	notesMu           sync.Mutex
	reposDir          string // default folder for new repository clones (<data>/repos); the repos_dir setting overrides it
	gitProtocols      string // GIT_ALLOW_PROTOCOL for repository fetch/push; "" = https:ssh (tests: file)
	repoClone         func(ctx context.Context, g ansible.GitSource, dir string, log io.Writer) (branch, sha string, err error)
	repoJobs          repoJobSet
	forgeAPIBase      string // test seam; empty derives API base from repository URL
	ghOAuthBase       string // test seam; empty uses https://github.com
	ghAPIBase         string // test seam; empty uses https://api.github.com
	ghOAuthStates     sync.Map // state token -> time.Time expiry
	globeCache        *globe.Cache
	geoResolver       *globe.Resolver
}

// htmlGzCache maps sha256(html) to its BestCompression gzip. Every NewServer re-prepares the same embedded
// page, and BestCompression is the costliest step there, so it is computed once per distinct page per process.
var htmlGzCache sync.Map

func (s *Server) prepareHTML(raw []byte) {
	s.htmlContent = raw
	sum := sha256.Sum256(raw)
	s.htmlETag = fmt.Sprintf(`"%x"`, sum[:8])

	// ponytail: pre-compress HTML in-memory with BestCompression so endpoint / requires zero CPU compression work per request and optimal wire size
	if gz, ok := htmlGzCache.Load(sum); ok {
		s.htmlContentGz = gz.([]byte)
		return
	}
	var buf bytes.Buffer
	gw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	_, _ = gw.Write(raw)
	_ = gw.Close()
	htmlGzCache.Store(sum, buf.Bytes())
	s.htmlContentGz = buf.Bytes()
}

func NewServer(db *store.DB, ins *inspector.Inspector, disp *notify.Dispatcher) *Server {
	s := &Server{
		db:             db,
		inspector:      ins,
		dispatcher:     disp,
		provisioner:    sshrunner.DefaultKeyProvisioner,
		transferMgr:    transfer.NewManager(db, nil),
		snapshotMgr:    snapshot.NewManager(db, nil),
		netdiagService: netdiag.NewService(db, ins),
		mux:            http.NewServeMux(),
		cfClient:       cloudflare.New,
		hub:            dockerhub.New(dockerhub.DefaultHubURL, dockerhub.DefaultIndexURL),
		vuln:           vulnintel.New(vulnintel.DefaultKEVURL, vulnintel.DefaultEPSSURL),
		osv:            osv.New(osv.DefaultBaseURL, osv.DefaultArchURL),
		galaxy:         ansible.NewGalaxyClient(ansible.DefaultGalaxyURL),
		ansibleRun:     ansible.Run,
		ansibleAvail:   ansible.Available,
		ansibleSync:    ansible.SyncGit,
		gitEditTree:    ansible.ReadRepoTree,
		gitEditFile:    ansible.ReadRepoFile,
		gitEditCommit:  ansible.CommitAndPush,
	}
	if db != nil {
		s.globeCache = globe.NewCache(db, globeCacheTTL)
		s.geoResolver = globe.NewResolver(db)
		if ins != nil {
			ins.SetOnInspectDone(func(int64) { s.invalidateGlobe() })
		}
		_, _ = db.MarkAnsibleRunsInterrupted()
		s.ansibleMgr = NewAnsibleRunManager(db, s.ansibleRun)
		_, _ = db.MarkAnsibleAdhocRunsInterrupted()
		s.ansibleAdhocMgr = NewAnsibleAdhocManager(db, s.adhocRunner)
		s.loadSessions()
	}
	s.prepareHTML(embeddedHTML)
	s.routes()
	s.refreshVaultRedactor()
	return s
}

func (s *Server) SetNetdiagService(ns *netdiag.Service) {
	s.netdiagService = ns
}

func (s *Server) SetKeyProvisioner(p sshrunner.KeyProvisioner) {
	s.provisioner = p
}

func (s *Server) SetTransferManager(tm *transfer.Manager) {
	s.transferMgr = tm
}
func (s *Server) SetSnapshotManager(sm *snapshot.Manager) {
	s.snapshotMgr = sm
}

func (s *Server) SetUpdaterManager(um *updater.Manager) {
	s.updaterMgr = um
}

func (s *Server) SetVersion(version string) {
	if version != "" {
		newHTML := bytes.ReplaceAll(embeddedHTML, []byte(`<span class="footer-badge">v1.0.0</span>`), []byte(fmt.Sprintf(`<span class="footer-badge">%s</span>`, html.EscapeString(version))))
		s.prepareHTML(newHTML)
	}
}

func (s *Server) SetDocsFS(dfs fs.FS) {
	s.docsFS = dfs
	// Preload every embedded document once so /api/docs never calls embed.FS.ReadFile
	// on the request path (the pprof heap profile showed this as the top allocator).
	s.docsCache = make(map[string][]byte, 8)
	files := map[string]string{
		"readme_en":    "README.md",
		"readme_id":    "README.id.md",
		"guide_en":     "docs/user-guide.md",
		"guide_id":     "docs/user-guide.id.md",
		"changelog_en": "CHANGELOG.md",
	}
	for key, path := range files {
		if data, err := fs.ReadFile(dfs, path); err == nil {
			s.docsCache[key] = data
		}
	}
}
func (s *Server) SetTerraformRunManager(mgr *TerraformRunManager) {
	s.tfMgr = mgr
	s.wireTFEvents()
}

// SetReposDir sets the default folder new repository clones are created in.
func (s *Server) SetReposDir(dir string) { s.reposDir = dir }

// SetVPNManager wires the tunnel supervisor into every Host connection path.
func (s *Server) SetVPNManager(m *vpnnet.Manager) {
	s.vpnMgr = m
	if s.inspector != nil {
		s.inspector.SetPathResolver(m)
	}
	if s.transferMgr != nil {
		s.transferMgr.SetPathResolver(m)
	}
}

// hostTarget builds the dial target for a Host, including its bastion chain (ProxyJump).
func (s *Server) hostTarget(h *store.Host) (sshrunner.Target, error) {
	t, err := s.hopTarget(h)
	if err != nil {
		return t, err
	}
	chain, err := s.db.JumpChain(h)
	if err != nil {
		return t, err
	}
	hops := make([]sshrunner.Target, 0, len(chain))
	for _, b := range chain {
		bt, err := s.hopTarget(b)
		if err != nil {
			return t, fmt.Errorf("bastion %s: %w", b.Name, err)
		}
		hops = append(hops, bt)
	}
	t.Via = sshrunner.Chain(hops)
	return t, nil
}

// hopTarget builds the dial target for one Host without its bastions: credentials and VPN path (nil path means direct dialing).
func (s *Server) hopTarget(h *store.Host) (sshrunner.Target, error) {
	key, err := s.db.ResolveHostPrivateKey(h)
	if err != nil {
		return sshrunner.Target{}, err
	}
	t := sshrunner.Target{Host: h.Host, Port: h.Port, User: h.User, Key: key, Agent: h.SSHAgent, AgentFingerprint: h.SSHAgentFingerprint, LegacySSH: h.AllowLegacySSH}
	if s.vpnMgr == nil || h.NetworkID == 0 {
		return t, nil
	}
	path, err := s.vpnMgr.Ensure(context.Background(), h.NetworkID)
	if err != nil {
		return t, fmt.Errorf("%w: network down: %v", sshrunner.ErrNetworkUnavailable, err)
	}
	t.Net = path
	return t, nil
}

func (s *Server) SetTerraformDataDir(dataDir string) {
	if s.db != nil {
		s.tfMgr = NewTerraformRunManager(s.db, dataDir, nil, nil)
		s.wireTFEvents()
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// vendorGzCache maps name → gzip bytes; embedded vendor files are immutable and ~15, so it is bounded
var vendorGzCache sync.Map

func writeVendorGz(w http.ResponseWriter, name string, gz []byte) {
	ct := mime.TypeByExtension(path.Ext(name))
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Content-Length", strconv.Itoa(len(gz)))
	_, _ = w.Write(gz) // #nosec G705 -- static vendor asset with a type derived from its file extension
}

func (s *Server) routes() {
	// Static / UI
	s.mux.HandleFunc("/", s.handleIndex)
	s.mux.HandleFunc("/favicon.ico", s.handleFavicon)

	// In-App Documentation (Public & Private)
	s.mux.HandleFunc("/api/docs", s.handleDocs)

	// App bundles: first-party UI modules, concatenated from embedded static/app/<dir>
	// Core UI modules: native ES modules served per-file so relative imports resolve.
	s.mux.Handle("/app/core/", http.StripPrefix("/app/core/", http.HandlerFunc(serveCoreModules)))
	s.mux.HandleFunc("/app/ansible.js", serveAppBundle("ansible", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/ansible.css", serveAppBundle("ansible", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/terraform.css", serveAppBundle("terraform", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/terraform.js", serveAppBundle("terraform", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/repos.js", serveAppBundle("repos", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/repos.css", serveAppBundle("repos", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/firewall.js", serveAppBundle("firewall", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/dockerhub.js", serveAppBundle("dockerhub", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/dockerhub.css", serveAppBundle("dockerhub", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/vulnintel.js", serveAppBundle("vulnintel", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/vulnintel.css", serveAppBundle("vulnintel", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/osvvulns.js", serveAppBundle("osvvulns", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/osvvulns.css", serveAppBundle("osvvulns", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/exposedcves.js", serveAppBundle("exposedcves", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/exposedcves.css", serveAppBundle("exposedcves", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/dockersec.js", serveAppBundle("dockersec", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/security-center.js", serveAppBundle("security-center", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/security-center.css", serveAppBundle("security-center", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/dockersec.css", serveAppBundle("dockersec", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/accounts.js", serveAppBundle("accounts", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/palette.js", serveAppBundle("palette", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/palette.css", serveAppBundle("palette", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/portfwd.js", serveAppBundle("portfwd", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/portfwd.css", serveAppBundle("portfwd", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/fleetsearch.js", serveAppBundle("fleetsearch", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/fleetsearch.css", serveAppBundle("fleetsearch", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/diskusage.js", serveAppBundle("diskusage", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/diskusage.css", serveAppBundle("diskusage", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/domains.js", serveAppBundle("domains", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/domains.css", serveAppBundle("domains", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/shortcuts.js", serveAppBundle("shortcuts", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/dbbackup.js", serveAppBundle("dbbackup", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/dbbackup.css", serveAppBundle("dbbackup", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/agent.js", serveAppBundle("agent", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/agent.css", serveAppBundle("agent", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/iacscan.js", serveAppBundle("iacscan", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/iacscan.css", serveAppBundle("iacscan", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/fim.js", serveAppBundle("fim", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/scanprogress.js", serveAppBundle("scanprogress", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/scanprogress.css", serveAppBundle("scanprogress", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/dockerprogress.js", serveAppBundle("dockerprogress", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/dockerprogress.css", serveAppBundle("dockerprogress", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/globe.js", serveAppBundle("globe", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/globe.css", serveAppBundle("globe", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/globe-admin1.js", serveAppBundle("globe-admin1", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/globe-admin2.js", serveAppBundle("globe-admin2", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/globe-admin0fine.js", serveAppBundle("globe-admin0fine", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/globe-admin2-hires/", serveGlobeHiresChunk())
	s.mux.HandleFunc("/app/vault.js", serveAppBundle("vault", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/vault.css", serveAppBundle("vault", ".css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app/notes.js", serveAppBundle("notes", ".js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("/app/notes.css", serveAppBundle("notes", ".css", "text/css; charset=utf-8"))

	// Vendor static assets (airgapped / local cache)
	vendorHandler := http.StripPrefix("/vendor/", http.FileServer(http.FS(vendorFS())))
	s.mux.HandleFunc("/vendor/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("Vary", "Accept-Encoding")
		// ponytail: gzip vendor js/css on first request (xterm 283KB→~70KB); HEAD/Range/non-gzip fall through
		name := path.Clean(strings.TrimPrefix(r.URL.Path, "/vendor/"))
		ext := path.Ext(name)
		if r.Method != http.MethodGet || r.Header.Get("Range") != "" ||
			!strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") ||
			(ext != ".js" && ext != ".css") {
			vendorHandler.ServeHTTP(w, r)
			return
		}
		if gz, ok := vendorGzCache.Load(name); ok {
			writeVendorGz(w, name, gz.([]byte))
			return
		}
		raw, err := fs.ReadFile(vendorFS(), name)
		if err != nil {
			vendorHandler.ServeHTTP(w, r)
			return
		}
		var buf bytes.Buffer
		gw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		_, _ = gw.Write(raw)
		_ = gw.Close()
		vendorGzCache.Store(name, buf.Bytes())
		writeVendorGz(w, name, buf.Bytes())
	})

	// Auth & 2FA
	s.mux.HandleFunc("/api/login", s.handleLogin)
	s.mux.HandleFunc("/api/login/2fa", s.handleLogin2FA)
	s.mux.HandleFunc("/api/logout", s.handleLogout)
	s.mux.HandleFunc("/api/me", s.handleMe)
	s.mux.HandleFunc("/api/password", s.authMiddleware(s.handleChangePassword))
	s.mux.HandleFunc("/api/2fa/status", s.authMiddleware(s.handle2FAStatus))
	s.mux.HandleFunc("/api/2fa/setup", s.authMiddleware(s.handle2FASetup))
	s.mux.HandleFunc("/api/2fa/qr", s.authMiddleware(s.handle2FAQR))
	s.mux.HandleFunc("/api/2fa/enable", s.authMiddleware(s.handle2FAEnable))
	s.mux.HandleFunc("/api/2fa/disable", s.authMiddleware(s.handle2FADisable))

	// Hosts
	s.mux.HandleFunc("/api/hosts", s.authMiddleware(s.handleHosts))
	s.mux.HandleFunc("/api/vpn/", s.authMiddleware(s.handleVPN))
	s.mux.HandleFunc("/api/hosts/", s.authMiddleware(s.handleHostDetailRoute))

	// SSH Keys
	s.mux.HandleFunc("/api/ssh-agent", s.authMiddleware(s.handleSSHAgent))
	s.mux.HandleFunc("/api/ssh-keys", s.authMiddleware(s.handleSSHKeys))
	s.mux.HandleFunc("/api/ssh-keys/", s.authMiddleware(s.handleSSHKeyDetail))

	// Rules
	s.mux.HandleFunc("/api/rules/", s.authMiddleware(s.handleRuleRoute))

	// Global Notes & Pins
	s.mux.HandleFunc("/api/notes", s.authMiddleware(s.handleGlobalNotes))
	s.mux.HandleFunc("/api/pins", s.authMiddleware(s.handleGlobalPins))

	// Settings & Alerts
	s.mux.HandleFunc("/api/settings", s.authMiddleware(s.handleSettings))
	s.mux.HandleFunc("/api/settings/github/oauth/start", s.authMiddleware(s.handleGitHubOAuthStart))
	s.mux.HandleFunc("/api/settings/github/oauth/callback", s.authMiddleware(s.handleGitHubOAuthCallback))
	s.mux.HandleFunc("/api/settings/github/oauth/disconnect", s.authMiddleware(s.handleGitHubOAuthDisconnect))
	s.mux.HandleFunc("/api/settings/test-notify", s.authMiddleware(s.handleTestNotify))
	s.mux.HandleFunc("/api/settings/regenerate-ssh-key", s.authMiddleware(s.handleRegenerateSSHKey))
	s.mux.HandleFunc("/api/alerts", s.authMiddleware(s.handleAlerts))
	s.mux.HandleFunc("/api/alerts/", s.authMiddleware(s.handleAlertDetail))

	// Cross-Host Transfers
	s.mux.HandleFunc("/api/transfers", s.authMiddleware(s.handleTransfers))
	s.mux.HandleFunc("/api/transfers/s3", s.authMiddleware(s.handleS3Upload))
	s.mux.HandleFunc("/api/s3/accounts", s.authMiddleware(s.handleS3Accounts))
	s.mux.HandleFunc("/api/s3/accounts/", s.authMiddleware(s.handleS3AccountRoute))
	s.mux.HandleFunc("/api/transfers/", s.authMiddleware(s.handleTransferDetail))

	// Terminal Presets
	s.mux.HandleFunc("/api/presets", s.authMiddleware(s.handlePresets))
	s.mux.HandleFunc("/api/presets/", s.authMiddleware(s.handlePresetDetail))

	// Bulk Exec
	s.mux.HandleFunc("/api/exec/bulk", s.authMiddleware(s.handleExecBulk))

	// WebSockets (Terminal & Docker Logs)
	s.mux.HandleFunc("/ws/terminal", s.authMiddleware(s.handleWSTerminal))
	s.mux.HandleFunc("/ws/docker/logs", s.authMiddleware(s.handleWSDockerLogs))
	s.mux.HandleFunc("/ws/kube/logs", s.authMiddleware(s.handleWSKubeLogs))
	s.mux.HandleFunc("/api/kube/clusters/contexts", s.authMiddleware(s.handleKubeClustersContexts))
	s.mux.HandleFunc("/api/kube/clusters", s.authMiddleware(s.handleKubeClusters))
	s.mux.HandleFunc("/api/kube/clusters/", s.authMiddleware(s.handleKubeClusterRoute))
	s.mux.HandleFunc("/api/kube/host-clusters/", s.authMiddleware(s.handleKubeHostCluster))
	s.mux.HandleFunc("/api/teleport/profiles", s.authMiddleware(s.handleTeleportProfiles))
	s.mux.HandleFunc("/api/teleport/profiles/parse-command", s.authMiddleware(s.handleTeleportParseCommand))
	s.mux.HandleFunc("/api/teleport/profiles/", s.authMiddleware(s.handleTeleportProfileRoute))
	s.mux.HandleFunc("/api/teleport/clusters/", s.authMiddleware(s.handleTeleportClusterRoute))
	s.mux.HandleFunc("/api/teleport/cli/status", s.authMiddleware(s.handleTeleportCLIStatus))
	s.mux.HandleFunc("/api/teleport/cli/check-update", s.authMiddleware(s.handleTeleportCLICheckUpdate))
	s.mux.HandleFunc("/api/teleport/cli/install", s.authMiddleware(s.handleTeleportCLIInstall))
	// kubectl CLI manager: the kubectl External Cluster operations run with
	s.mux.HandleFunc("/api/kube/cli/update-check", s.authMiddleware(s.handleKubeCliUpdateCheck))
	s.mux.HandleFunc("/api/kube/cli/install", s.authMiddleware(s.handleKubeCliInstall))
	s.mux.HandleFunc("/api/kube/cli/switch", s.authMiddleware(s.handleKubeCliSwitch))
	s.mux.HandleFunc("/api/kube/cli/versions/", s.authMiddleware(s.handleKubeCliVersion))
	s.mux.HandleFunc("/api/k8s/cli-status", s.authMiddleware(s.handleKubeCliStatus))
	s.mux.HandleFunc("/api/k8s/helm/install", s.authMiddleware(s.handleKubeHelmInstall))
	s.mux.HandleFunc("/api/k8s/manifests", s.authMiddleware(s.handleKubeManifests))
	s.mux.HandleFunc("/api/k8s/manifests/", s.authMiddleware(s.handleKubeManifestRoute))
	s.mux.HandleFunc("/api/cloudflare/accounts", s.authMiddleware(s.handleCloudflareAccounts))
	s.mux.HandleFunc("/api/cloudflare/accounts/", s.authMiddleware(s.handleCloudflareAccountRoute))
	s.mux.HandleFunc("/api/dockerhub/", s.authMiddleware(s.handleDockerHub))
	s.mux.HandleFunc("/api/docker/overview", s.authMiddleware(s.handleDockerOverview))
	s.mux.HandleFunc("/api/security/overview", s.authMiddleware(s.handleSecurityOverview))
	s.mux.HandleFunc("/api/security/vuln-databases", s.authMiddleware(s.handleVulnDatabases))
	s.mux.HandleFunc("/api/security/exposure", s.authMiddleware(s.handleFleetExposure))
	s.mux.HandleFunc("/api/security/keys", s.authMiddleware(s.handleFleetKeys))
	// Ansible Playbooks & Runs
	s.mux.HandleFunc("/api/ansible/status", s.authMiddleware(s.handleAnsibleStatus))
	s.mux.HandleFunc("/api/ansible/playbooks", s.authMiddleware(s.handleAnsiblePlaybooks))
	s.mux.HandleFunc("/api/ansible/playbooks/import", s.authMiddleware(s.handleAnsibleImport))
	s.mux.HandleFunc("/api/ansible/playbooks/analyze", s.authMiddleware(s.handleAnsiblePlaybookAnalyze))
	s.mux.HandleFunc("/api/ansible/playbooks/outline", s.authMiddleware(s.handleAnsiblePlaybookOutline))
	s.mux.HandleFunc("/api/ansible/playbooks/compose", s.authMiddleware(s.handleAnsiblePlaybookCompose))
	s.mux.HandleFunc("/api/ansible/playbooks/format", s.authMiddleware(s.handleAnsiblePlaybookFormat))
	s.mux.HandleFunc("/api/ansible/roles", s.authMiddleware(s.handleAnsibleRoles))
	s.mux.HandleFunc("/api/ansible/playbooks/", s.authMiddleware(s.handleAnsiblePlaybookRoute))
	s.mux.HandleFunc("/api/ansible/runs", s.authMiddleware(s.handleAnsibleRuns))
	s.mux.HandleFunc("/api/ansible/config", s.authMiddleware(s.handleAnsibleConfig))
	s.mux.HandleFunc("/api/ansible/assets", s.authMiddleware(s.handleAnsibleAssets))
	s.mux.HandleFunc("/api/ansible/assets/", s.authMiddleware(s.handleAnsibleAssetRoute))
	s.mux.HandleFunc("/api/ansible/library", s.authMiddleware(s.handleAnsibleLibrary))
	s.mux.HandleFunc("/api/ansible/library/", s.authMiddleware(s.handleAnsibleLibraryRoute))
	s.mux.HandleFunc("/api/ansible/runs/", s.authMiddleware(s.handleAnsibleRunRoute))
	s.mux.HandleFunc("/api/ansible/schedules", s.authMiddleware(s.handleAnsibleSchedules))
	s.mux.HandleFunc("/api/ansible/schedules/", s.authMiddleware(s.handleAnsibleScheduleRoute))
	s.mux.HandleFunc("/api/ansible/adhoc", s.authMiddleware(s.handleAnsibleAdhoc))
	s.mux.HandleFunc("/api/ansible/adhoc/", s.authMiddleware(s.handleAnsibleAdhocRoute))
	s.mux.HandleFunc("/api/ansible/hosts/", s.authMiddleware(s.handleAnsibleHostFacts))
	s.mux.HandleFunc("/api/ansible/explorer", s.authMiddleware(s.handleAnsibleExplorer))
	s.mux.HandleFunc("/api/ansible/update-check", s.authMiddleware(s.handleAnsibleUpdateCheck))
	s.mux.HandleFunc("/api/ansible/install", s.authMiddleware(s.handleCLIInstall))
	// Terraform Management
	s.mux.HandleFunc("/api/repos", s.authMiddleware(s.handleRepos))
	s.mux.HandleFunc("/api/repos/", s.authMiddleware(s.handleRepoRoute))
	// IaC and secret scanning of the sources on this server (repos, Terraform workspaces, Ansible projects)
	s.mux.HandleFunc("/api/iac-scan", s.authMiddleware(s.handleIacScan))
	s.mux.HandleFunc("/api/iac-scan/", s.authMiddleware(s.handleIacScan))
	s.mux.HandleFunc("/api/terraform/status", s.authMiddleware(s.handleTerraformStatus))
	s.mux.HandleFunc("/api/terraform/templates", s.authMiddleware(s.handleTerraformTemplates))
	s.mux.HandleFunc("/api/terraform/workspaces", s.authMiddleware(s.handleTerraformWorkspaces))
	s.mux.HandleFunc("/api/terraform/workspaces/", s.authMiddleware(s.handleTerraformWorkspaceRoute))
	s.mux.HandleFunc("/api/terraform/runs", s.authMiddleware(s.handleTerraformRunsFeed))
	s.mux.HandleFunc("/api/terraform/runs/", s.authMiddleware(s.handleTerraformRunRoute))
	s.mux.HandleFunc("/api/terraform/varsets", s.authMiddleware(s.handleTerraformVarsets))
	s.mux.HandleFunc("/api/terraform/varsets/", s.authMiddleware(s.handleTerraformVarsetRoute))
	s.mux.HandleFunc("/api/cloud-accounts/", s.authMiddleware(s.handleCloudAccountDiscovery))
	s.mux.HandleFunc("/api/terraform/cloud-accounts", s.authMiddleware(s.handleTerraformCloudAccounts))
	s.mux.HandleFunc("/api/terraform/cloud-accounts/", s.authMiddleware(s.handleTerraformCloudAccountRoute))
	s.mux.HandleFunc("/api/terraform/policies", s.authMiddleware(s.handleTerraformPolicies))
	s.mux.HandleFunc("/api/terraform/policies/", s.authMiddleware(s.handleTerraformPolicyRoute))
	s.mux.HandleFunc("/api/terraform/audit", s.authMiddleware(s.handleTerraformAudit))
	s.mux.HandleFunc("/api/terraform/update-check", s.authMiddleware(s.handleTerraformUpdateCheck))
	s.mux.HandleFunc("/api/terraform/install", s.authMiddleware(s.handleCLIInstall))
	s.mux.HandleFunc("/api/terraform/modules", s.authMiddleware(s.handleTerraformModules))
	s.mux.HandleFunc("/api/terraform/modules/", s.authMiddleware(s.handleTerraformModuleRoute))
	s.mux.HandleFunc("/api/terraform/registry/", s.authMiddleware(s.handleTerraformRegistry))
	s.mux.HandleFunc("/api/terraform/notifications", s.authMiddleware(s.handleTerraformNotifications))
	s.mux.HandleFunc("/api/terraform/notifications/test", s.authMiddleware(s.handleTerraformNotificationsTest))
	s.mux.HandleFunc("/api/terraform/webhook/", s.handleTerraformWebhook) // public, bypasses authMiddleware
	// SSH Direct-TCPIP Reverse Proxy Tunnel
	s.mux.HandleFunc("/api/tunnel/", s.authMiddleware(s.handleTunnelRedirect))
	s.mux.HandleFunc("/ws/pkg/upgrade", s.authMiddleware(s.handleWSPkgUpgrade))

	// Snapshots & GitHub Backup
	s.mux.HandleFunc("/api/snapshot/status", s.handleSnapshotStatus)
	s.mux.HandleFunc("/api/snapshot/bootstrap/start-fresh", s.handleSnapshotStartFresh)
	s.mux.HandleFunc("/api/snapshot/export", s.authMiddleware(s.handleSnapshotExport))
	s.mux.HandleFunc("/api/snapshot/import", s.handleSnapshotImport)
	s.mux.HandleFunc("/api/snapshot/github/sync", s.authMiddleware(s.handleSnapshotGitHubSync))
	s.mux.HandleFunc("/api/snapshot/github/restore", s.handleSnapshotGitHubRestore)
	s.mux.HandleFunc("/api/snapshot/verify", s.authMiddleware(s.handleSnapshotVerify))

	// Self-Update & Release Management
	s.mux.HandleFunc("/api/update/check", s.authMiddleware(s.handleUpdateCheck))
	s.mux.HandleFunc("/api/update/apply", s.authMiddleware(s.handleUpdateApply))
	s.mux.HandleFunc("/api/update/restart", s.authMiddleware(s.handleUpdateRestart))

	// Live Event Stream (Activity Console)
	s.mux.HandleFunc("/api/logs/stream", s.authMiddleware(s.handleLogsStream))
	// 3D Globe Network Radar (ADR 0090)
	s.mux.HandleFunc("/api/network-radar/globe", s.authMiddleware(s.handleGlobe))
	s.mux.HandleFunc("/api/network-radar/globe/geo", s.authMiddleware(s.handleGlobeSetGeo))

	// Network Diagnostics (ADR Network Diagnostic)
	s.mux.HandleFunc("/api/netdiag/stream", s.authMiddleware(s.handleNetDiagStream))

	s.registerPortForwardRoutes()
	s.registerMCPRoutes()
	s.registerFleetSearchRoutes()
	s.registerDiskUsageRoutes()
	s.registerDomainRoutes()
	s.registerShortcutRoutes()
	s.registerDatabaseRoutes()
	s.registerAgentRoutes()
	s.registerTriageRoutes()
	s.registerVaultRoutes()
	s.registerNotesRoutes()
}

func (s *Server) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("pantau_session")
		if err != nil || cookie.Value == "" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		exp, ok := s.sessions.Load(cookie.Value)
		if !ok || time.Now().After(exp.(time.Time)) {
			s.dropSession(cookie.Value)
			http.Error(w, `{"error":"session_expired"}`, http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// sessionTTL is how long a browser stays signed in: the cookie is a year out and
// the row in SQLite lives as long, so a restart of Pantau (or of the machine)
// does not ask for the password again. Logout, or a clear of the browser's
// cookies, ends it earlier.
const sessionTTL = 365 * 24 * time.Hour

func (s *Server) issueSession(w http.ResponseWriter, r *http.Request) string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		b = []byte(fmt.Sprintf("%d_%d", time.Now().UnixNano(), time.Now().Unix()))
	}
	token := hex.EncodeToString(b)
	expiry := time.Now().Add(sessionTTL)
	s.sessions.Store(token, expiry)
	// Persisted so that the cookie the browser already holds stays valid after a restart.
	if s.db != nil {
		if err := s.db.SaveSession(token, expiry); err != nil {
			logger.Warn("auth", "", fmt.Sprintf("persist admin session: %v", err))
		}
	}

	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- Secure is set per request by secureCookie (TLS-only); gosec cannot see through the helper
		Name:     "pantau_session",
		Value:    token,
		Path:     "/",
		Expires:  expiry,
		MaxAge:   int(sessionTTL / time.Second),
		Secure:   secureCookie(r),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	go s.scanFleetOnLogin()
	return token
}

// dropSession forgets a token in memory and in SQLite (logout, or expiry seen on a request).
func (s *Server) dropSession(token string) {
	if token == "" {
		return
	}
	s.sessions.Delete(token)
	if s.db != nil {
		if err := s.db.DeleteSession(token); err != nil {
			logger.Warn("auth", "", fmt.Sprintf("delete admin session: %v", err))
		}
	}
}

// loadSessions restores the sessions a previous run of this Pantau stored, so a
// browser that is already signed in does not have to log in again.
func (s *Server) loadSessions() {
	if s.db == nil {
		return
	}
	saved, err := s.db.LoadSessions(time.Now())
	if err != nil {
		logger.Warn("auth", "", fmt.Sprintf("load admin sessions: %v", err))
		return
	}
	for token, expiry := range saved {
		s.sessions.Store(token, expiry)
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	hash, err := s.db.GetSetting("admin_password_hash")
	if err != nil || hash == "" {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)); err != nil {
		logger.Warn("auth", "", "Admin login attempt failed (invalid password)")
		http.Error(w, `{"error":"invalid_password"}`, http.StatusUnauthorized)
		return
	}

	// Check if 2FA is active
	totpEnabled, _ := s.db.GetSetting("totp_enabled")
	if totpEnabled == "true" {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		tempToken := fmt.Sprintf("2fa_%s", hex.EncodeToString(b))
		s.temp2FAChallenges.Store(tempToken, &temp2FAChallenge{
			expiry:   time.Now().Add(5 * time.Minute),
			attempts: 0,
		})
		logger.Info("auth", "", "Admin login credentials valid, awaiting 2FA challenge")
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status":     "require_2fa",
			"temp_token": tempToken,
		})
		return
	}

	s.issueSession(w, r)
	logger.Info("auth", "", "Admin session established successfully")
	writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok"})
}

func (s *Server) handleLogin2FA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TempToken string `json:"temp_token"`
		Code      string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	val, ok := s.temp2FAChallenges.Load(req.TempToken)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_or_expired_token"})
		return
	}
	ch := val.(*temp2FAChallenge)
	if time.Now().After(ch.expiry) {
		s.temp2FAChallenges.Delete(req.TempToken)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_or_expired_token"})
		return
	}

	if ch.attempts >= 5 {
		s.temp2FAChallenges.Delete(req.TempToken)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "too_many_attempts"})
		return
	}
	ch.attempts++

	cleanCode := strings.TrimSpace(req.Code)
	secret, _ := s.db.GetSetting("totp_secret")
	lastStepStr, _ := s.db.GetSetting("last_totp_step")
	var lastStep int64
	if lastStepStr != "" {
		lastStep, _ = strconv.ParseInt(lastStepStr, 10, 64)
	}

	valid, matchedStep := ValidateTOTP(secret, cleanCode, lastStep, time.Now())
	if valid {
		_ = s.db.SetSetting("last_totp_step", strconv.FormatInt(matchedStep, 10))
		s.temp2FAChallenges.Delete(req.TempToken)
		s.issueSession(w, r)
		logger.Info("auth", "", "Admin 2FA token verified successfully")
		writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok"})
		return
	}

	// Check recovery codes
	hashesJSON, _ := s.db.GetSetting("totp_recovery_codes")
	var storedHashes []string
	if hashesJSON != "" {
		_ = json.Unmarshal([]byte(hashesJSON), &storedHashes)
	}
	recValid, remaining := ValidateRecoveryCode(cleanCode, storedHashes)
	if recValid {
		remBytes, _ := json.Marshal(remaining)
		_ = s.db.SetSetting("totp_recovery_codes", string(remBytes))
		s.temp2FAChallenges.Delete(req.TempToken)
		s.issueSession(w, r)
		logger.Warn("auth", "", "Admin 2FA recovery code used")
		writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok", "recovery_used": true})
		return
	}

	remainingAttempts := 5 - ch.attempts
	if remainingAttempts <= 0 {
		s.temp2FAChallenges.Delete(req.TempToken)
	}
	logger.Warn("auth", "", "Admin 2FA verification failed (invalid code)")
	writeJSON(w, http.StatusUnauthorized, map[string]interface{}{
		"error":              "invalid_code",
		"remaining_attempts": remainingAttempts,
	})
}

func (s *Server) handle2FAStatus(w http.ResponseWriter, r *http.Request) {
	enabled, _ := s.db.GetSetting("totp_enabled")
	hashesJSON, _ := s.db.GetSetting("totp_recovery_codes")
	var storedHashes []string
	if hashesJSON != "" {
		_ = json.Unmarshal([]byte(hashesJSON), &storedHashes)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"enabled":              enabled == "true",
		"recovery_codes_count": len(storedHashes),
	})
}

func (s *Server) handle2FASetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cookie, _ := r.Cookie("pantau_session")
	secret, err := GenerateTOTPSecret()
	if err != nil {
		http.Error(w, "failed to generate secret", http.StatusInternalServerError)
		return
	}
	plain, hashed, err := GenerateRecoveryCodes(8)
	if err != nil {
		http.Error(w, "failed to generate recovery codes", http.StatusInternalServerError)
		return
	}

	s.pending2FASetup.Store(cookie.Value, &pending2FASetupData{
		secret:        secret,
		recoveryCodes: plain,
		hashedCodes:   hashed,
		createdAt:     time.Now(),
	})

	otpauthURL := fmt.Sprintf("otpauth://totp/Pantau:admin?secret=%s&issuer=Pantau", secret)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"secret":         secret,
		"otpauth_url":    otpauthURL,
		"recovery_codes": plain,
	})
}

func (s *Server) handle2FAQR(w http.ResponseWriter, r *http.Request) {
	cookie, _ := r.Cookie("pantau_session")
	if cookie == nil || cookie.Value == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	val, ok := s.pending2FASetup.Load(cookie.Value)
	if !ok {
		http.Error(w, "no pending 2fa setup", http.StatusBadRequest)
		return
	}
	data := val.(*pending2FASetupData)
	otpauthURL := fmt.Sprintf("otpauth://totp/Pantau:admin?secret=%s&issuer=Pantau", data.secret)
	png, err := GenerateQRCodePNG(otpauthURL)
	if err != nil {
		http.Error(w, "failed to generate qr code", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(png)
}

func (s *Server) handle2FAEnable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cookie, _ := r.Cookie("pantau_session")
	if cookie == nil || cookie.Value == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	val, ok := s.pending2FASetup.Load(cookie.Value)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no_pending_setup"})
		return
	}
	data := val.(*pending2FASetupData)

	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	valid, _ := ValidateTOTP(data.secret, req.Code, 0, time.Now())
	if !valid {

		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_code"})
		return
	}

	hashedJSON, _ := json.Marshal(data.hashedCodes)
	_ = s.db.SetSetting("totp_enabled", "true")
	_ = s.db.SetSetting("totp_secret", data.secret)
	_ = s.db.SetSetting("totp_recovery_codes", string(hashedJSON))
	_ = s.db.SetSetting("last_totp_step", "0")
	s.pending2FASetup.Delete(cookie.Value)

	writeJSON(w, http.StatusOK, map[string]interface{}{"status": "enabled"})
}

func (s *Server) handle2FADisable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	// Verify password
	hash, err := s.db.GetSetting("admin_password_hash")
	if err != nil || hash == "" {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_password"})
		return
	}

	// Verify TOTP or recovery code
	cleanCode := strings.TrimSpace(req.Code)
	secret, _ := s.db.GetSetting("totp_secret")
	lastStepStr, _ := s.db.GetSetting("last_totp_step")
	var lastStep int64
	if lastStepStr != "" {
		lastStep, _ = strconv.ParseInt(lastStepStr, 10, 64)
	}

	valid, _ := ValidateTOTP(secret, cleanCode, lastStep, time.Now())
	if !valid {
		// Try recovery code
		hashesJSON, _ := s.db.GetSetting("totp_recovery_codes")
		var storedHashes []string
		if hashesJSON != "" {
			_ = json.Unmarshal([]byte(hashesJSON), &storedHashes)
		}
		recValid, _ := ValidateRecoveryCode(cleanCode, storedHashes)
		if !recValid {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_code"})
			return
		}
	}

	_ = s.db.SetSetting("totp_enabled", "false")
	_ = s.db.DeleteSetting("totp_secret")
	_ = s.db.DeleteSetting("totp_recovery_codes")
	_ = s.db.DeleteSetting("last_totp_step")

	writeJSON(w, http.StatusOK, map[string]interface{}{"status": "disabled"})
}

// secureCookie marks cookies Secure only when the request arrived over TLS, directly or via a TLS-terminating proxy.
// Plain-HTTP LAN installs keep working because a Secure cookie would never be stored there.
func secureCookie(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("pantau_session")
	if err == nil {
		s.dropSession(cookie.Value)
	}
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- Secure is set per request by secureCookie (TLS-only); gosec cannot see through the helper
		Name:     "pantau_session",
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		Secure:   secureCookie(r),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("pantau_session")
	authenticated := false
	if err == nil && cookie.Value != "" {
		if exp, ok := s.sessions.Load(cookie.Value); ok && time.Now().Before(exp.(time.Time)) {
			authenticated = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"authenticated": authenticated})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(req.NewPassword) < 4 {
		http.Error(w, "new password too short", http.StatusBadRequest)
		return
	}

	hash, _ := s.db.GetSetting("admin_password_hash")
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.OldPassword)); err != nil {
		http.Error(w, `{"error":"invalid_old_password"}`, http.StatusBadRequest)
		return
	}

	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	_ = s.db.SetSetting("admin_password_hash", string(newHash))
	_ = s.db.MarkBootstrapCompleted()
	writeJSON(w, http.StatusOK, map[string]string{"status": "password_updated"})
}

func (s *Server) validateCommissionDate(commDate string, existingHost *store.Host) error {
	commDate = strings.TrimSpace(commDate)
	if commDate == "" {
		return nil
	}
	ct, ok := inspector.ParseCommissionDate(commDate)
	if !ok {
		return errors.New("invalid commission date format (use YYYY-MM-DD)")
	}
	if inspector.IsFutureDate(ct) {
		return errors.New("commission date cannot be in the future")
	}
	if existingHost != nil && !inspector.IsVirtualSystem(existingHost.HardwareModel) && existingHost.BIOSDate != "" {
		if bt, ok := inspector.ParseBIOSDate(existingHost.BIOSDate); ok {
			if ct.Before(bt) {
				return fmt.Errorf("commission date (%s) cannot be earlier than motherboard BIOS date (%s)", ct.Format("2006-01-02"), bt.Format("Jan 2006"))
			}
		}
	}
	return nil
}

// redactHost blanks the stored private key before a Host leaves the API; has_custom_key tells the UI one exists.
func redactHost(h *store.Host) {
	if h == nil {
		return
	}
	h.HasCustomKey = h.HasCustomKey || strings.TrimSpace(h.CustomKey) != ""
	h.CustomKey = ""
}

func (s *Server) handleHosts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		hosts, err := s.db.ListHosts()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sums, err := s.db.ListSecuritySummaries()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		type hostRow struct {
			*store.Host
			Security *store.SecuritySummary `json:"security,omitempty"`
		}
		rows := make([]hostRow, len(hosts))
		for i := range hosts {
			redactHost(&hosts[i])
			rows[i].Host = &hosts[i]
			if sum, ok := sums[hosts[i].ID]; ok {
				rows[i].Security = &sum
			}
		}
		// ponytail: ETag on identity bytes so gzip and non-gzip clients share it
		body, err := json.Marshal(rows)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		body = append(body, '\n')
		sum := sha256.Sum256(body)
		etag := fmt.Sprintf(`"%x"`, sum[:8])
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Vary", "Accept-Encoding")
			var buf bytes.Buffer
			gw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
			_, _ = gw.Write(body)
			_ = gw.Close()
			_, _ = w.Write(buf.Bytes())
			return
		}
		_, _ = w.Write(body)
	case http.MethodPost:
		var req struct {
			store.Host
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		h := req.Host
		h.Name = strings.TrimSpace(h.Name)
		h.Host = strings.TrimSpace(h.Host)
		h.User = strings.TrimSpace(h.User)
		h.CommissionDate = strings.TrimSpace(h.CommissionDate)
		if h.Name == "" || h.Host == "" {
			http.Error(w, "name and host are required", http.StatusBadRequest)
			return
		}
		if err := s.validateCommissionDate(h.CommissionDate, nil); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h.KubeClusterID = ""
		if h.KubeMode == "" {
			h.KubeMode = "full"
		}
		if h.KubeMode != "full" && h.KubeMode != "no-exec" && h.KubeMode != "read-only" {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid kube_mode: must be full, no-exec, or read-only"})
			return
		}
		if h.Port <= 0 {
			h.Port = 22
		}
		if h.User == "" {
			h.User = "root"
		}
		if h.KeyID < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid key_id"})
			return
		}
		if err := s.validNetworkID(h.NetworkID); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
			return
		}
		if err := validSSHAgentSelection(&h); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
			return
		}
		h.NormalizeLocation()
		if err := s.validHostLocation(&h); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
			return
		}
		var libKey *store.SSHKey
		if h.KeyID > 0 {
			var err error
			libKey, err = s.db.GetSSHKey(h.KeyID)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if libKey == nil {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": fmt.Sprintf("ssh key %d not found", h.KeyID)})
				return
			}
			h.CustomKey = ""
		}

		// If one-time password provided, attempt key provisioning
		if strings.TrimSpace(req.Password) != "" {
			var pubKey string
			if h.KeyID > 0 {
				pubKey = libKey.PublicKey
			} else {
				var err error
				pubKey, err = s.db.GetSetting("ssh_public_key")
				if err != nil || pubKey == "" {
					http.Error(w, "global ssh public key not found", http.StatusInternalServerError)
					return
				}
			}
			target, terr := s.hostTarget(&h)
			if terr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": fmt.Sprintf("Injeksi SSH Key gagal: %v", terr)})
				return
			}
			if err := s.provisioner(target, req.Password, pubKey); err != nil {
				logger.Error("ssh", h.Name, fmt.Sprintf("SSH key provisioning failed: %v", err))
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{
					"error": fmt.Sprintf("Injeksi SSH Key gagal: %v", err),
				})
				return
			}
			logger.Info("ssh", h.Name, "SSH public key provisioned successfully")
		}

		id, err := s.db.CreateHost(&h)
		if err != nil {
			writeHostStoreError(w, err)
			return
		}
		h.ID = id
		s.invalidateGlobe()
		s.resolveHostGeo(h)
		redactHost(&h)
		writeJSON(w, http.StatusCreated, h)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleHostDetailRoute(w http.ResponseWriter, r *http.Request) {
	subpath := strings.TrimPrefix(r.URL.Path, "/api/hosts/")
	parts := strings.Split(subpath, "/")
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, "host id required", http.StatusBadRequest)
		return
	}
	if parts[0] == "reorder" {
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			IDs []int64 `json:"ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := s.db.ReorderHosts(req.IDs); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}

	if len(parts) == 2 && parts[1] == "hostkey-reset" {
		s.handleHostKeyReset(w, r, parts[0])
		return
	}

	if parts[0] == "import" {
		s.handleHostImport(w, r, parts[1:])
		return
	}

	if parts[0] == "groups" {
		s.handleHostGroups(w, r)
		return
	}

	if parts[0] == "inspect-all" {
		if r.Method == http.MethodGet {
			s.inspectAllMu.Lock()
			active := s.inspectAllActive || (s.inspector != nil && s.inspector.InFlightCount() > 0)
			elapsed := time.Since(s.lastInspectAll)
			remaining := 0
			if !s.lastInspectAll.IsZero() && elapsed < 15*time.Second {
				remaining = int(math.Ceil((15*time.Second - elapsed).Seconds()))
			}
			s.inspectAllMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"in_flight":     active,
				"cooldown":      remaining > 0,
				"remaining_sec": remaining,
			})
			return
		}

		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		s.inspectAllMu.Lock()
		if s.inspectAllActive || (s.inspector != nil && s.inspector.InFlightCount() > 0) {
			s.inspectAllMu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]interface{}{
				"ok":        false,
				"in_flight": true,
				"error":     "Inspeksi untuk host sedang berjalan, harap tunggu hingga selesai.",
			})
			return
		}

		elapsed := time.Since(s.lastInspectAll)
		if !s.lastInspectAll.IsZero() && elapsed < 15*time.Second {
			remaining := int(math.Ceil((15*time.Second - elapsed).Seconds()))
			s.inspectAllMu.Unlock()
			writeJSON(w, http.StatusTooManyRequests, map[string]interface{}{
				"ok":            false,
				"cooldown":      true,
				"remaining_sec": remaining,
				"error":         fmt.Sprintf("Cooldown aktif. Harap tunggu %d detik sebelum melakukan inspeksi ulang.", remaining),
			})
			return
		}

		hosts, err := s.db.ListHosts()
		if err != nil {
			s.inspectAllMu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if len(hosts) == 0 {
			s.inspectAllMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"ok":      true,
				"count":   0,
				"message": "Tidak ada host terdaftar",
			})
			return
		}

		s.inspectAllActive = true
		s.inspectAllMu.Unlock()

		// ponytail: Bounded worker pool (max 5 concurrent host inspections) prevents host flooding and CPU exhaustion.
		go func() {
			defer func() {
				s.inspectAllMu.Lock()
				s.inspectAllActive = false
				s.lastInspectAll = time.Now()
				s.inspectAllMu.Unlock()
			}()
			sem := make(chan struct{}, 5)
			var wg sync.WaitGroup
			for _, h := range hosts {
				wg.Add(1)
				sem <- struct{}{}
				go func(id int64) {
					defer func() {
						<-sem
						wg.Done()
					}()
					_ = s.inspector.InspectHost(id)
				}(h.ID)
			}
			wg.Wait()
		}()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":      true,
			"count":   len(hosts),
			"message": fmt.Sprintf("Inspection started for %d hosts", len(hosts)),
		})
		return
	}

	hostID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.Error(w, "invalid host id", http.StatusBadRequest)
		return
	}
	if len(parts) == 1 {
		// /api/hosts/{id}
		switch r.Method {
		case http.MethodGet:
			host, err := s.db.GetHost(hostID)
			if err != nil || host == nil {
				http.Error(w, "host not found", http.StatusNotFound)
				return
			}
			redactHost(host)
			rules, _ := s.db.ListDesiredRules(hostID)
			items, _ := s.db.ListActualItems(hostID)
			incidents, _ := s.db.ListIncidents(hostID, 20)
			runs, _ := s.db.ListInspectionRuns(hostID, 50)
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"host":         host,
				"rules":        rules,
				"actual_items": items,
				"incidents":    incidents,
				"runs":         runs,
			})
		case http.MethodPut:
			var req struct {
				store.Host
				KeepCustomKey bool `json:"keep_custom_key"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			h := req.Host
			h.ID = hostID
			h.Name = strings.TrimSpace(h.Name)
			h.Host = strings.TrimSpace(h.Host)
			h.User = strings.TrimSpace(h.User)
			h.CommissionDate = strings.TrimSpace(h.CommissionDate)

			existing, _ := s.db.GetHost(hostID)
			if existing == nil {
				http.Error(w, "host not found", http.StatusNotFound)
				return
			}
			// The API never returns the stored key, so a blank custom_key plus keep_custom_key means "unchanged".
			if req.KeepCustomKey && h.KeyID == 0 && strings.TrimSpace(h.CustomKey) == "" {
				h.CustomKey = existing.CustomKey
			}
			if err := s.validateCommissionDate(h.CommissionDate, existing); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			h.KubeClusterID = existing.KubeClusterID
			if h.KubeMode == "" {
				h.KubeMode = existing.KubeMode
				if h.KubeMode == "" {
					h.KubeMode = "full"
				}
			} else if h.KubeMode != "full" && h.KubeMode != "no-exec" && h.KubeMode != "read-only" {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid kube_mode: must be full, no-exec, or read-only"})
				return
			}
			if h.KeyID < 0 {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid key_id"})
				return
			}
			if err := s.validNetworkID(h.NetworkID); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
				return
			}
			if err := validSSHAgentSelection(&h); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
				return
			}
			h.NormalizeLocation()
			if err := s.validHostLocation(&h); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
				return
			}
			if h.KeyID > 0 {
				libKey, err := s.db.GetSSHKey(h.KeyID)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				if libKey == nil {
					writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": fmt.Sprintf("ssh key %d not found", h.KeyID)})
					return
				}
				h.CustomKey = ""
			}

			if err := s.db.UpdateHost(&h); err != nil {
				writeHostStoreError(w, err)
				return
			}
			s.invalidateGlobe()
			s.resolveHostGeo(h)
			if s.inspector != nil {
				_ = s.inspector.RecalculateHostLifecycle(hostID)
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "updated"})
		case http.MethodDelete:
			s.evictTunnelRunner(hostID)
			s.portFwd.stopHost(hostID)
			if err := s.db.DeleteHost(hostID); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			s.invalidateGlobe()
			writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	action := parts[1]
	switch action {
	case "packages":
		if len(parts) >= 3 && parts[2] == "scan" {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			// ponytail: Cooldown guard (60s) prevents aggressive SSH scanning stampedes.
			lastScanned, _ := s.db.GetHostPackagesLastScanned(hostID)
			if !lastScanned.IsZero() && time.Since(lastScanned) < 60*time.Second {
				rem := int(60 - time.Since(lastScanned).Seconds())
				if rem > 0 {
					writeJSON(w, http.StatusTooManyRequests, map[string]interface{}{
						"error":              fmt.Sprintf("Scan cooldown active. Please wait %d seconds.", rem),
						"cooldown_remaining": rem,
					})
					return
				}
			}

			if s.inspector == nil {
				http.Error(w, "inspector not available", http.StatusInternalServerError)
				return
			}

			if err := s.inspector.ScanPackages(hostID); err != nil {
				if errors.Is(err, inspector.ErrPackageScanInProgress) {
					writeJSON(w, http.StatusConflict, map[string]interface{}{"error": "Package scan already in progress for this host"})
					return
				}
				writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
				return
			}
			pkgs, _ := s.db.GetHostPackages(hostID)
			if pkgs == nil {
				pkgs = []*store.HostPackage{}
			}
			w.Header().Set("X-Last-Scanned", time.Now().UTC().Format(time.RFC3339))
			w.Header().Set("X-Cooldown-Remaining", "60")
			writeJSON(w, http.StatusOK, pkgs)
			return
		}

		if len(parts) >= 3 && parts[2] == "upgrade-preview" {
			s.handlePackagesUpgradePreview(w, r, hostID)
			return
		}

		if len(parts) >= 4 && parts[2] == "updates" && parts[3] == "check" {
			s.handlePackageUpdates(w, r, hostID, true)
			return
		}

		if len(parts) >= 3 && parts[2] == "updates" {
			s.handlePackageUpdates(w, r, hostID, false)
			return
		}

		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		pkgs, err := s.db.GetHostPackages(hostID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if pkgs == nil {
			pkgs = []*store.HostPackage{}
		}
		lastScanned, _ := s.db.GetHostPackagesLastScanned(hostID)
		if !lastScanned.IsZero() {
			w.Header().Set("X-Last-Scanned", lastScanned.UTC().Format(time.RFC3339))
			elapsed := time.Since(lastScanned)
			if elapsed < 60*time.Second {
				rem := int(60 - elapsed.Seconds())
				if rem > 0 {
					w.Header().Set("X-Cooldown-Remaining", strconv.Itoa(rem))
				}
			}
		}
		writeJSON(w, http.StatusOK, pkgs)
		return

	case "exposure":
		s.handleHostExposure(w, r, hostID, parts[2:])
		return

	case "security":
		s.handleHostSecurity(w, r, hostID, parts[2:])
		return

	case "commission-date":
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			CommissionDate string `json:"commission_date"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		req.CommissionDate = strings.TrimSpace(req.CommissionDate)
		host, err := s.db.GetHost(hostID)
		if err != nil || host == nil {
			http.Error(w, "host not found", http.StatusNotFound)
			return
		}
		if err := s.validateCommissionDate(req.CommissionDate, host); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		host.CommissionDate = req.CommissionDate
		if err := s.db.UpdateHost(host); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if s.inspector != nil {
			_ = s.inspector.RecalculateHostLifecycle(hostID)
		}
		updated, _ := s.db.GetHost(hostID)
		redactHost(updated)
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "host": updated})

	case "notes":
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Notes string `json:"notes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := s.db.UpdateHostNotes(hostID, req.Notes); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case "test":
		// POST /api/hosts/{id}/test
		host, err := s.db.GetHost(hostID)
		if err != nil || host == nil {
			http.Error(w, "host not found", http.StatusNotFound)
			return
		}
		runner, err := s.inspector.GetRunnerForHost(host)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		defer runner.Close()

		stdout, stderr, exitCode, err := runner.Exec("uname -srm; uptime")
		if err != nil || exitCode != 0 {
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": fmt.Sprintf("exit %d: %s %s", exitCode, stdout, stderr)})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "output": strings.TrimSpace(stdout)})

	case "inject-key":
		// POST /api/hosts/{id}/inject-key
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Password) == "" {
			http.Error(w, "password required", http.StatusBadRequest)
			return
		}
		host, err := s.db.GetHost(hostID)
		if err != nil || host == nil {
			http.Error(w, "host not found", http.StatusNotFound)
			return
		}

		var pubKey string
		if host.KeyID > 0 {
			libKey, err := s.db.GetSSHKey(host.KeyID)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "error": err.Error()})
				return
			}
			if libKey == nil {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": fmt.Sprintf("ssh key %d not found", host.KeyID)})
				return
			}
			pubKey = libKey.PublicKey
		} else {
			var err error
			pubKey, err = s.db.GetSetting("ssh_public_key")
			if err != nil || pubKey == "" {
				writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "error": "global public key missing"})
				return
			}
		}

		target, terr := s.hostTarget(host)
		if terr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": fmt.Sprintf("injeksi gagal: %v", terr)})
			return
		}
		if err := s.provisioner(target, req.Password, pubKey); err != nil {
			logger.Error("ssh", host.Name, fmt.Sprintf("SSH key provisioning failed: %v", err))
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": fmt.Sprintf("injeksi gagal: %v", err)})
			return
		}
		logger.Info("ssh", host.Name, "SSH public key provisioned successfully")

		// Test connection immediately with key to confirm
		runner, err := s.inspector.GetRunnerForHost(host)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": fmt.Sprintf("key injected but verify connection failed: %v", err)})
			return
		}
		defer runner.Close()

		stdout, _, _, err := runner.Exec("uname -srm")
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": fmt.Sprintf("verify failed: %v", err)})
			return
		}

		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":      true,
			"message": fmt.Sprintf("Public key berhasil di-inject ke %s! Verifikasi SSH sukses: %s", host.Host, strings.TrimSpace(stdout)),
		})
		return

	case "inspect":
		// POST /api/hosts/{id}/inspect
		host, err := s.db.GetHost(hostID)
		if err != nil || host == nil {
			http.Error(w, "host not found", http.StatusNotFound)
			return
		}

		// 1. In-flight guard: check if host is currently being inspected
		if s.inspector.IsInspecting(hostID) {
			writeJSON(w, http.StatusConflict, map[string]interface{}{
				"ok":        false,
				"in_flight": true,
				"error":     "Inspeksi untuk host ini sedang berjalan, harap tunggu hingga selesai.",
			})
			return
		}

		// 2. Cooldown guard: 15 seconds per host
		if host.LastInspected != nil {
			elapsed := time.Since(*host.LastInspected)
			if elapsed < 15*time.Second {
				remaining := int(math.Ceil((15*time.Second - elapsed).Seconds()))
				writeJSON(w, http.StatusTooManyRequests, map[string]interface{}{
					"ok":            false,
					"cooldown":      true,
					"remaining_sec": remaining,
					"error":         fmt.Sprintf("Host baru saja diinspeksi %d detik lalu. Harap tunggu %d detik lagi.", int(elapsed.Seconds()), remaining),
				})
				return
			}
		}

		// Execute inspection
		err = s.inspector.InspectHost(hostID)
		if err != nil {
			if errors.Is(err, inspector.ErrAlreadyInspecting) {
				writeJSON(w, http.StatusConflict, map[string]interface{}{
					"ok":        false,
					"in_flight": true,
					"error":     "Inspeksi untuk host ini sedang berjalan, harap tunggu hingga selesai.",
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		// ponytail: Trigger geo resolution if public IP was discovered by inspection, then invalidate globe cache.
		if host, _ = s.db.GetHost(hostID); host != nil {
			s.resolveHostGeo(*host)
		}
		s.invalidateGlobe()
		redactHost(host)
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "host": host})
		return

	case "runs":
		// GET /api/hosts/{id}/runs?filter=issues&limit=100
		filter := r.URL.Query().Get("filter")
		limit := 100
		if lStr := r.URL.Query().Get("limit"); lStr != "" {
			if l, err := strconv.Atoi(lStr); err == nil && l > 0 {
				limit = l
			}
		}
		runs, err := s.db.ListInspectionRuns(hostID, limit, filter)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if runs == nil {
			runs = []store.InspectionRun{}
		}
		writeJSON(w, http.StatusOK, runs)

	case "baseline":
		// POST /api/hosts/{id}/baseline
		rules, err := s.inspector.GenerateBaseline(hostID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, rules)

	case "rules":
		// /api/hosts/{id}/rules
		// /api/hosts/{id}/rules/fim/{baseline|diff}
		if len(parts) >= 4 && parts[2] == "fim" {
			switch parts[3] {
			case "baseline":
				s.handleFIMBaseline(w, r, hostID)
				return
			case "diff":
				ruleID, err := strconv.ParseInt(r.URL.Query().Get("rule_id"), 10, 64)
				if err != nil || ruleID <= 0 {
					http.Error(w, "rule_id required", http.StatusBadRequest)
					return
				}
				s.handleFIMRuleDiff(w, r, hostID, ruleID)
				return
			}
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			rules, _ := s.db.ListDesiredRules(hostID)
			writeJSON(w, http.StatusOK, rules)
		case http.MethodPost:
			var rData store.DesiredRule
			if err := json.NewDecoder(r.Body).Decode(&rData); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			rData.Target = strings.TrimSpace(rData.Target)
			if rData.Target == "" || strings.ContainsAny(rData.Target, ";;&|`$\n\r") {
				http.Error(w, "invalid target: shell metacharacters not allowed", http.StatusBadRequest)
				return
			}
			switch rData.Kind {
			case "http":
				if err := inspector.ValidateHTTPTarget(rData.Target); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if _, err := inspector.ParseHTTPExpected(rData.Expected); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
			case "tls":
				if _, err := inspector.ParseTLSTarget(rData.Target); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if _, err := inspector.ParseTLSExpected(rData.Expected); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
			case "backup":
				if err := inspector.ValidateBackupPattern(rData.Target); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if _, err := inspector.ParseBackupExpected(rData.Expected); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
			case "disk":
				if err := inspector.ValidateDiskTarget(rData.Target); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
			case "file_integrity":
				if err := inspector.ValidateFIMTarget(rData.Target); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if _, err := inspector.ParseFIMExpected(rData.Expected); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
			}
			rData.HostID = hostID
			if err := s.db.SaveDesiredRule(&rData); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, rData)
		}

	case "docker":
		// GET /api/hosts/{id}/docker -> live container list
		if len(parts) == 2 && r.Method == http.MethodGet {
			containers, err := s.inspector.ListDockerContainers(hostID)
			if err != nil {
				writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "containers": containers})
			return
		}
		// GET /api/hosts/{id}/docker/{stats|volumes|networks} -> read-only live snapshots
		if len(parts) == 3 && r.Method == http.MethodGet && (parts[2] == "stats" || parts[2] == "volumes" || parts[2] == "networks") {
			var (
				payload map[string]interface{}
				err     error
			)
			switch parts[2] {
			case "stats":
				var stats []inspector.DockerStat
				if stats, err = s.inspector.ListDockerStats(hostID); err == nil {
					payload = map[string]interface{}{"stats": stats}
				}
			case "volumes":
				var volumes []inspector.DockerVolume
				if volumes, err = s.inspector.ListDockerVolumes(hostID); err == nil {
					payload = map[string]interface{}{"volumes": volumes}
				}
			case "networks":
				var networks []inspector.DockerNetwork
				if networks, err = s.inspector.ListDockerNetworks(hostID); err == nil {
					payload = map[string]interface{}{"networks": networks}
				}
			}
			if err != nil {
				writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": err.Error()})
				return
			}
			payload["ok"] = true
			writeJSON(w, http.StatusOK, payload)
			return
		}
		// Container misconfiguration audit and image vulnerability scans
		if s.handleDockerSecurity(w, r, hostID, parts) {
			return
		}
		// Portainer-style management endpoints (images, system, stacks, inspect, container/image/volume/network ops)
		if s.handleDockerManage(w, r, hostID, parts) {
			return
		}
		http.Error(w, "not found", http.StatusNotFound)

	case "kube":
		if s.handleKubeManage(w, r, hostID, parts) {
			return
		}
		http.Error(w, "not found", http.StatusNotFound)

	case "systemd":
		// GET /api/hosts/{id}/systemd -> read-only live list of systemd service units
		if len(parts) == 2 && r.Method == http.MethodGet {
			services, supported, err := s.inspector.ListSystemdServices(hostID)
			if err != nil {
				writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "supported": supported, "services": services})
			return
		}
		// GET /api/hosts/{id}/systemd/detail?unit=x.service[&errors=1] -> status, properties, journal, diagnosis
		if len(parts) == 3 && parts[2] == "detail" && r.Method == http.MethodGet {
			q := r.URL.Query()
			detail, err := s.inspector.SystemdDetail(hostID, q.Get("unit"), q.Get("errors") == "1", q.Get("retry_sudo") == "1")
			if err != nil {
				status := http.StatusOK
				if errors.Is(err, inspector.ErrSystemdInvalidUnit) {
					status = http.StatusBadRequest
				}
				writeJSON(w, status, map[string]interface{}{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "detail": detail})
			return
		}
		// POST /api/hosts/{id}/systemd/action {unit, action: start|stop|restart}
		if len(parts) == 3 && parts[2] == "action" && r.Method == http.MethodPost {
			var act struct {
				Unit   string `json:"unit"`
				Action string `json:"action"`
			}
			if err := json.NewDecoder(r.Body).Decode(&act); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			res, err := s.inspector.SystemdAction(hostID, act.Unit, act.Action)
			if err != nil {
				status := http.StatusInternalServerError
				switch {
				case errors.Is(err, inspector.ErrSystemdProtected):
					status = http.StatusForbidden
				case errors.Is(err, inspector.ErrSystemdInvalidUnit), strings.HasPrefix(err.Error(), "unsupported action"):
					status = http.StatusBadRequest
				}
				writeJSON(w, status, map[string]interface{}{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": res.Succeeded(), "result": res})
			return
		}
		http.Error(w, "not found", http.StatusNotFound)

	case "files":
		s.handleFilesRoute(hostID, parts[2:], w, r)

	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (s *Server) handleRuleRoute(w http.ResponseWriter, r *http.Request) {
	subpath := strings.TrimPrefix(r.URL.Path, "/api/rules/")
	id, err := strconv.ParseInt(subpath, 10, 64)
	if err != nil {
		http.Error(w, "invalid rule id", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodDelete {
		_ = s.db.DeleteDesiredRule(id)
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		return
	}
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

var protectedSystemPrefixes = []string{
	"/bin", "/boot", "/dev", "/etc", "/lib", "/lib64", "/lib32", "/proc", "/root", "/sbin", "/sys", "/usr", "/run",
}

func isProtectedPathString(p string) bool {
	clean := path.Clean(p)
	if !path.IsAbs(clean) {
		clean = path.Clean("/" + clean)
	}
	if clean == "/" || clean == "." {
		return true
	}
	for _, prefix := range protectedSystemPrefixes {
		if clean == prefix || strings.HasPrefix(clean, prefix+"/") {
			return true
		}
	}
	return false
}

func isProtectedPath(p string, sftpClient *sftp.Client) bool {
	if isProtectedPathString(p) {
		return true
	}
	if sftpClient == nil {
		return false
	}
	clean := path.Clean(p)
	if !path.IsAbs(clean) {
		clean = path.Clean("/" + clean)
	}

	curr := clean
	for curr != "" && curr != "." {
		if real, err := sftpClient.RealPath(curr); err == nil {
			if isProtectedPathString(real) {
				return true
			}
			break
		}
		parent := path.Dir(curr)
		if parent == curr {
			break
		}
		curr = parent
	}
	return false
}

// measureBytes runs a command that prints one integer (du, df). The error is set only when the command could not
// run or timed out; an unsupported flag (macOS has no `du -b`) prints nothing and yields 0 with no error.
func measureBytes(runner sshrunner.Runner, cmd string, timeout time.Duration) (int64, error) {
	out, _, _, err := runner.ExecTimeout(cmd, timeout)
	if err != nil {
		return 0, err
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	return n, nil
}

const archiveStreamLimit = 30 * time.Minute

// pipeWithLimit streams a remote command to out and aborts it when the browser goes away or the limit passes
// (PipeCommand alone has no deadline, so a vanished client left tar running on the host).
func pipeWithLimit(ctx context.Context, runner sshrunner.Runner, cmd string, out io.Writer) error {
	done := make(chan error, 1)
	go func() { done <- runner.PipeCommand(cmd, nil, out) }()
	timer := time.NewTimer(archiveStreamLimit)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = runner.Close()
		<-done
		return ctx.Err()
	case <-timer.C:
		_ = runner.Close()
		<-done
		return fmt.Errorf("archive stream exceeded %v", archiveStreamLimit)
	}
}

func (s *Server) handleFilesRoute(hostID int64, subparts []string, w http.ResponseWriter, r *http.Request) {
	if len(subparts) == 0 {
		http.Error(w, "missing file action", http.StatusBadRequest)
		return
	}
	host, err := s.db.GetHost(hostID)
	if err != nil || host == nil {
		http.Error(w, "host not found", http.StatusNotFound)
		return
	}
	action := subparts[0]
	if action == "pins" {
		switch r.Method {
		case http.MethodGet:
			pins, err := s.db.GetFilePins(hostID)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, pins)
			return
		case http.MethodPost:
			var req struct {
				Path  string `json:"path"`
				IsDir bool   `json:"is_dir"`
				Note  string `json:"note"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "invalid request body", http.StatusBadRequest)
				return
			}
			req.Path = strings.TrimSpace(req.Path)
			if req.Path == "" {
				http.Error(w, "path is required", http.StatusBadRequest)
				return
			}
			if err := s.db.SaveFilePin(hostID, req.Path, req.IsDir, req.Note); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok"})
			return
		case http.MethodDelete:
			filePath := r.URL.Query().Get("path")
			if filePath == "" {
				http.Error(w, "path query parameter required", http.StatusBadRequest)
				return
			}
			if err := s.db.DeleteFilePin(hostID, filePath); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"status": "deleted"})
			return
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
	}

	if s.inspector == nil {
		http.Error(w, "inspector not available", http.StatusInternalServerError)
		return
	}
	runner, err := s.inspector.GetRunnerForHost(host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer runner.Close()

	// Optional elevated access: run the host's sftp-server (and exec-based file commands) as another user via sudo.
	runAs := strings.TrimSpace(r.URL.Query().Get("as"))
	if runAs != "" {
		if err := sshrunner.ValidateRunAsUser(runAs); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	asCmd := func(cmd string) string {
		if runAs == "" {
			return cmd
		}
		return fmt.Sprintf("sudo -n -u %s sh -c %s", shellQuote(runAs), shellQuote(cmd))
	}

	var sftpClient *sftp.Client
	if runAs != "" {
		sftpClient, err = runner.SFTPAs(runAs)
		if err != nil {
			logger.Warn("files", host.Name, fmt.Sprintf("elevated file access as %s refused: %v", runAs, err))
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		logger.Info("files", host.Name, fmt.Sprintf("elevated file access as %s: %s %s", runAs, action, r.URL.Query().Get("path")))
	} else {
		sftpClient, err = runner.SFTP()
		if err != nil {
			http.Error(w, fmt.Sprintf("sftp error: %v", err), http.StatusInternalServerError)
			return
		}
	}
	defer sftpClient.Close()

	switch action {
	case "list":
		dirPath := r.URL.Query().Get("path")
		if dirPath == "" {
			dirPath = "/"
		}
		entries, err := sftpClient.ReadDir(dirPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		type FileEntry struct {
			Name        string `json:"name"`
			IsDir       bool   `json:"is_dir"`
			Size        int64  `json:"size"`
			Mode        string `json:"mode"`
			ModTime     string `json:"mod_time"`
			IsProtected bool   `json:"is_protected"`
		}
		dirProtected := isProtectedPath(dirPath, sftpClient)
		var list []FileEntry
		for _, e := range entries {
			entryPath := path.Join(dirPath, e.Name())
			itemProtected := dirProtected
			if !itemProtected {
				if isProtectedPathString(entryPath) {
					itemProtected = true
				} else if e.Mode()&os.ModeSymlink != 0 {
					itemProtected = isProtectedPath(entryPath, sftpClient)
				}
			}
			list = append(list, FileEntry{
				Name:        e.Name(),
				IsDir:       e.IsDir(),
				Size:        e.Size(),
				Mode:        e.Mode().String(),
				ModTime:     e.ModTime().Format("2006-01-02 15:04"),
				IsProtected: itemProtected,
			})
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"path":         dirPath,
			"is_protected": dirProtected,
			"files":        list,
		})
	case "read":
		path := r.URL.Query().Get("path")
		if path == "" {
			http.Error(w, "path required", http.StatusBadRequest)
			return
		}
		f, err := sftpClient.Open(path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer f.Close()

		// The editor saves its whole buffer back: a file that does not fit must not open at all, or the
		// truncated buffer would overwrite the original with its first 2 MiB.
		const maxEditBytes = 2 * 1024 * 1024
		data, err := io.ReadAll(io.LimitReader(f, maxEditBytes+1))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(data) > maxEditBytes {
			http.Error(w, "file is larger than 2 MB: download it or edit it in the terminal", http.StatusRequestEntityTooLarge)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"path":    path,
			"content": string(data),
		})

	case "write":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if isProtectedPath(req.Path, sftpClient) {
			http.Error(w, "protected path: cannot modify system location", http.StatusForbidden)
			return
		}
		f, err := sftpClient.Create(req.Path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer f.Close()

		_, err = f.Write([]byte(req.Content))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})

	case "upload":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		targetDir := r.URL.Query().Get("dir")
		if targetDir == "" {
			targetDir = "/"
		}
		overwrite := r.URL.Query().Get("overwrite") == "true"
		file, header, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer file.Close()

		destPath := path.Join(targetDir, header.Filename)
		if isProtectedPath(destPath, sftpClient) {
			http.Error(w, "protected path: cannot upload to system location", http.StatusForbidden)
			return
		}
		if !overwrite {
			if _, err := sftpClient.Stat(destPath); err == nil {
				http.Error(w, "file already exists", http.StatusConflict)
				return
			}
		}
		dest, err := sftpClient.Create(destPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer dest.Close()

		_, err = io.Copy(dest, file)
		if err != nil {
			logger.Error("transfer", host.Name, fmt.Sprintf("File upload failed (%s): %v", destPath, err))
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		logger.Info("transfer", host.Name, fmt.Sprintf("File uploaded: %s", destPath))
		writeJSON(w, http.StatusOK, map[string]string{"status": "uploaded", "path": destPath})

	case "size":
		targetPath := r.URL.Query().Get("path")
		if targetPath == "" {
			http.Error(w, "path required", http.StatusBadRequest)
			return
		}
		size, err := measureBytes(runner, asCmd(fmt.Sprintf(`du -sb %s 2>/dev/null | cut -f1`, shellQuote(targetPath))), 5*time.Minute)
		if err != nil {
			http.Error(w, "could not measure the size: "+err.Error(), http.StatusGatewayTimeout)
			return
		}
		avail, _ := measureBytes(runner, asCmd(fmt.Sprintf(`df -PB1 %s 2>/dev/null | tail -n 1 | awk '{print $4}'`, shellQuote(path.Dir(targetPath)))), 30*time.Second)
		writeJSON(w, http.StatusOK, map[string]int64{
			"size":      size,
			"available": avail,
		})

	case "duplicate":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Path    string `json:"path"`
			NewName string `json:"new_name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		req.Path = strings.TrimSpace(req.Path)
		req.NewName = strings.TrimSpace(req.NewName)
		if req.Path == "" || req.NewName == "" {
			http.Error(w, "path and new_name required", http.StatusBadRequest)
			return
		}
		if strings.Contains(req.NewName, "/") || strings.Contains(req.NewName, "\\") || req.NewName == "." || req.NewName == ".." {
			http.Error(w, "invalid new_name", http.StatusBadRequest)
			return
		}
		parentDir := path.Dir(req.Path)
		destPath := path.Join(parentDir, req.NewName)

		if isProtectedPath(req.Path, sftpClient) || isProtectedPath(destPath, sftpClient) {
			http.Error(w, "protected path: cannot duplicate in system location", http.StatusForbidden)
			return
		}

		// Collision check: verify target file/folder does not exist
		if _, err := sftpClient.Stat(destPath); err == nil {
			http.Error(w, "file or folder already exists", http.StatusConflict)
			return
		}

		// Disk Space Safety Check:
		// Measure source size and available space on target partition (+ 100MB safety buffer)
		sourceSize, err := measureBytes(runner, asCmd(fmt.Sprintf(`du -sb %s 2>/dev/null | cut -f1`, shellQuote(req.Path))), 5*time.Minute)
		if err != nil {
			// Fail closed: an unmeasured source would skip the guard and cp -a could fill the disk.
			http.Error(w, "could not measure the source size, so the disk-space check cannot run: "+err.Error(), http.StatusGatewayTimeout)
			return
		}
		availBytes, _ := measureBytes(runner, asCmd(fmt.Sprintf(`df -PB1 %s 2>/dev/null | tail -n 1 | awk '{print $4}'`, shellQuote(parentDir))), 30*time.Second)

		const safetyBuffer = 100 * 1024 * 1024 // 100 MB buffer
		if availBytes > 0 && sourceSize > 0 && availBytes < (sourceSize+safetyBuffer) {
			http.Error(w, fmt.Sprintf("insufficient disk space: required %d bytes (+ 100MB buffer), available %d bytes", sourceSize, availBytes), http.StatusInsufficientStorage)
			return
		}

		// ponytail: Use native remote cp -a to perform instant atomic copy with preserved permissions
		cmd := asCmd(fmt.Sprintf("cp -a -- %s %s", shellQuote(req.Path), shellQuote(destPath)))
		_, stderr, exitCode, err := runner.ExecTimeout(cmd, 30*time.Minute)
		if err != nil || exitCode != 0 {
			msg := strings.TrimSpace(stderr)
			if err != nil {
				msg = err.Error()
			}
			http.Error(w, fmt.Sprintf("duplication failed (a partial copy may remain at %s): %s", destPath, msg), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status": "duplicated",
			"path":   destPath,
		})

	case "download":
		targetPath := r.URL.Query().Get("path")
		if targetPath == "" {
			http.Error(w, "path required", http.StatusBadRequest)
			return
		}
		st, err := sftpClient.Stat(targetPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if st.IsDir() {
			base := path.Base(targetPath)
			parent := path.Dir(targetPath)

			hasZipOut, _, _, _ := runner.Exec("which zip 2>/dev/null")
			hasZip := strings.TrimSpace(hasZipOut) != ""

			// Ensure remote zip/tar is immediately aborted if client cancels download request
			doneChan := make(chan struct{})
			defer close(doneChan)
			go func() {
				select {
				case <-r.Context().Done():
					_ = runner.Close()
				case <-doneChan:
				}
			}()

			if hasZip {
				w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", base+".zip"))
				w.Header().Set("Content-Type", "application/zip")
				cmd := asCmd(fmt.Sprintf(`cd %s && zip -r -q - %s`, shellQuote(parent), shellQuote(base)))
				_ = pipeWithLimit(r.Context(), runner, cmd, w)
			} else {
				w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", base+".tar.gz"))
				w.Header().Set("Content-Type", "application/gzip")
				cmd := asCmd(fmt.Sprintf(`tar -czf - -C %s %s`, shellQuote(parent), shellQuote(base)))
				_ = pipeWithLimit(r.Context(), runner, cmd, w)
			}
			return
		}

		f, err := sftpClient.Open(targetPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer f.Close()

		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(targetPath)))
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.Copy(w, f)

	case "backup":
		// Several paths (repeat ?path=) streamed to the browser as one tar.gz.
		var rels []string
		seen := map[string]bool{}
		for _, p := range r.URL.Query()["path"] {
			p = path.Clean(strings.TrimSpace(p))
			if !path.IsAbs(p) || p == "/" {
				http.Error(w, "backup needs absolute paths below /", http.StatusBadRequest)
				return
			}
			if seen[p] {
				continue
			}
			if _, err := sftpClient.Stat(p); err != nil {
				http.Error(w, fmt.Sprintf("%s: %v", p, err), http.StatusBadRequest)
				return
			}
			seen[p] = true
			rels = append(rels, shellQuote(strings.TrimPrefix(p, "/")))
		}
		if len(rels) == 0 || len(rels) > 50 {
			http.Error(w, "backup needs 1 to 50 paths", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", slugName(host.Name)+"-backup-"+time.Now().Format("20060102-150405")+".tar.gz"))
		w.Header().Set("Content-Type", "application/gzip")
		// -C / with relative members keeps the tree layout and avoids tar's leading-slash rewrite.
		if err := pipeWithLimit(r.Context(), runner, asCmd("tar -czf - -C / -- "+strings.Join(rels, " ")), w); err != nil {
			logger.Warn("files", host.Name, fmt.Sprintf("backup of %d path(s) ended with error: %v", len(rels), err))
			return
		}
		logger.Info("files", host.Name, fmt.Sprintf("backup streamed: %d path(s)", len(rels)))

	case "delete":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Path      string `json:"path"`
			Recursive bool   `json:"recursive"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if isProtectedPath(req.Path, sftpClient) {
			http.Error(w, "protected path: cannot delete system location", http.StatusForbidden)
			return
		}
		// Lstat: a symlink to a folder is removed as a link, never followed.
		st, err := sftpClient.Lstat(req.Path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		switch {
		case !st.IsDir():
			err = sftpClient.Remove(req.Path)
		case req.Recursive:
			err = sftpClient.RemoveAll(req.Path)
		default:
			err = sftpClient.RemoveDirectory(req.Path)
			if err != nil {
				if entries, lerr := sftpClient.ReadDir(req.Path); lerr == nil && len(entries) > 0 {
					http.Error(w, "folder is not empty", http.StatusConflict)
					return
				}
			}
		}
		if err == nil {
			if _, serr := sftpClient.Lstat(req.Path); serr == nil {
				err = fmt.Errorf("%s is still there after the delete", req.Path)
			}
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})

	case "chmod":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Path string `json:"path"`
			Mode string `json:"mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if isProtectedPath(req.Path, sftpClient) {
			http.Error(w, "protected path: cannot modify system location", http.StatusForbidden)
			return
		}
		modeInt, _ := strconv.ParseUint(req.Mode, 8, 32)
		_ = sftpClient.Chmod(req.Path, os.FileMode(modeInt))
		writeJSON(w, http.StatusOK, map[string]string{"status": "chmod_ok"})

	default:
		http.Error(w, "unsupported file action", http.StatusBadRequest)
	}
}

func (s *Server) handleGlobalNotes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		notes, err := s.db.GetGlobalNotes()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"notes": notes})
	case http.MethodPut, http.MethodPost:
		var req struct {
			Notes string `json:"notes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := s.db.SetGlobalNotes(req.Notes); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleGlobalPins(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pins, err := s.db.GetAllFilePins()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, pins)
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		pubKey, _ := s.db.GetSetting("ssh_public_key")
		tgToken, _ := s.db.GetSetting("telegram_token")
		tgChat, _ := s.db.GetSetting("telegram_chat_id")
		webhook, _ := s.db.GetSetting("webhook_url")
		poll, _ := s.db.GetSetting("poll_interval_sec")
		if poll == "" {
			poll = "300"
		}
		ghEnabled, _ := s.db.GetSetting("github_backup_enabled")
		ghRepo, _ := s.db.GetSetting("github_repo")
		ghToken, _ := s.db.GetSetting("github_token")
		ghBranch, _ := s.db.GetSetting("github_branch")
		ghPath, _ := s.db.GetSetting("github_file_path")
		ghOAuthClientID, _ := s.db.GetSetting("github_oauth_client_id")
		ghOAuthSecret, _ := s.db.GetSetting("github_oauth_client_secret")
		ghOAuthUser, _ := s.db.GetSetting("github_oauth_user")
		snapPass, _ := s.db.GetSetting("snapshot_passphrase")
		backupInterval, _ := s.db.GetSetting("backup_interval_hours")
		if backupInterval == "" {
			backupInterval = "24"
		}
		securityScanInterval, _ := s.db.GetSetting("security_scan_interval_hours")
		if securityScanInterval == "" {
			securityScanInterval = "24"
		}
		lastBackupTime, _ := s.db.GetSetting("last_backup_time")
		lastBackupStatus, _ := s.db.GetSetting("last_backup_status")

		ntfyURL, _ := s.db.GetSetting("ntfy_url")
		ntfyToken, _ := s.db.GetSetting("ntfy_token")
		slackURL, _ := s.db.GetSetting("slack_webhook_url")
		discordURL, _ := s.db.GetSetting("discord_webhook_url")

		smtpHost, _ := s.db.GetSetting("smtp_host")
		smtpPort, _ := s.db.GetSetting("smtp_port")
		if smtpPort == "" {
			smtpPort = "587"
		}
		smtpUser, _ := s.db.GetSetting("smtp_user")
		smtpPass, _ := s.db.GetSetting("smtp_pass")
		smtpFrom, _ := s.db.GetSetting("smtp_from")
		smtpTo, _ := s.db.GetSetting("smtp_to")
		smtpSecurity, _ := s.db.GetSetting("smtp_security")
		if smtpSecurity == "" {
			smtpSecurity = "starttls"
		}

		debounceRuns, _ := s.db.GetSetting("alert_debounce_runs")
		vulnIntel, _ := s.db.GetSetting(vulnIntelSetting)
		osvEnabled, _ := s.db.GetSetting(osvEnabledSetting)
		if debounceRuns == "" {
			debounceRuns = "1"
		}
		iacGate, _ := s.db.GetSetting(iacGateSetting)

		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ssh_public_key":               pubKey,
			"telegram_token":               tgToken,
			"telegram_chat_id":             tgChat,
			"webhook_url":                  webhook,
			"poll_interval_sec":            poll,
			"github_backup_enabled":        ghEnabled,
			"github_repo":                  ghRepo,
			"github_token":                 ghToken,
			"github_branch":                ghBranch,
			"github_file_path":             ghPath,
			"github_oauth_client_id":       ghOAuthClientID,
			"github_oauth_secret_set":      ghOAuthSecret != "",
			"github_oauth_user":            ghOAuthUser,
			"snapshot_passphrase":          snapPass,
			"backup_interval_hours":        backupInterval,
			"last_backup_time":             lastBackupTime,
			"security_scan_interval_hours": securityScanInterval,
			"last_backup_status":           lastBackupStatus,
			"ntfy_url":                     ntfyURL,
			"ntfy_token_set":               ntfyToken != "",
			"slack_webhook_url":            slackURL,
			"discord_webhook_url":          discordURL,
			"smtp_host":                    smtpHost,
			"smtp_port":                    smtpPort,
			"smtp_user":                    smtpUser,
			"smtp_pass_set":                smtpPass != "",
			"smtp_from":                    smtpFrom,
			"smtp_to":                      smtpTo,
			"smtp_security":                smtpSecurity,
			"alert_debounce_runs":          debounceRuns,
			vulnIntelSetting:               vulnIntel,
			osvEnabledSetting:              osvEnabled,
			iacGateSetting:                 iacGate,
		})
	case http.MethodPost:
		var req map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		// Validate URLs: ntfy_url, slack_webhook_url, discord_webhook_url
		for _, urlKey := range []string{"ntfy_url", "slack_webhook_url", "discord_webhook_url"} {
			if raw, ok := req[urlKey]; ok {
				val := strings.TrimSpace(fmt.Sprint(raw))
				if val != "" {
					u, err := url.Parse(val)
					if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid URL for %s: must be http:// or https://", urlKey)})
						return
					}
				}
			}
		}

		for k, rawVal := range req {
			if k == "ssh_public_key" || k == "ssh_private_key" || k == "admin_password_hash" {
				continue
			}
			v := fmt.Sprint(rawVal)
			if k == "github_oauth_client_secret" && strings.TrimSpace(v) == "" {
				continue
			}
			if k == "poll_interval_sec" {
				if sec, err := strconv.Atoi(v); err == nil {
					if sec <= 0 {
						v = "0"
					} else if sec < 30 {
						v = "30"
					}
				}
			}
			if k == "security_scan_interval_hours" {
				val, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil || val < 0 {
					v = "24"
				} else if val == 0 {
					v = "0"
				} else if val > 720 {
					v = "720"
				} else {
					v = strconv.Itoa(val)
				}
			}
			if k == vulnIntelSetting {
				if v == "1" || v == "true" {
					v = "1"
				} else {
					v = "0"
				}
			}
			if k == osvEnabledSetting {
				if v == "1" || v == "true" {
					v = "1"
				} else {
					v = "0"
				}
			}
			if k == iacGateSetting {
				if v == "1" || v == "true" {
					v = "1"
				} else {
					v = "0"
				}
			}
			if k == "alert_debounce_runs" {
				val, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil || val < 1 {
					v = "1"
				} else if val > 10 {
					v = "10"
				} else {
					v = strconv.Itoa(val)
				}
			}
			if k == "smtp_security" {
				sec := strings.ToLower(strings.TrimSpace(v))
				if sec != "tls" && sec != "none" {
					sec = "starttls"
				}
				v = sec
			}
			if k == "smtp_port" {
				p, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil || p <= 0 || p > 65535 {
					v = "587"
				} else {
					v = strconv.Itoa(p)
				}
			}

			_ = s.db.SetSetting(k, v)
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "settings_saved"})
	}
}

func (s *Server) handleRegenerateSSHKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	newPub, err := s.db.RegenerateGlobalSSHKey()
	if err != nil {
		http.Error(w, fmt.Sprintf("failed to regenerate ssh key: %v", err), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"status":         "ok",
		"ssh_public_key": newPub,
	})
}

func (s *Server) handleTestNotify(w http.ResponseWriter, r *http.Request) {
	resp := s.dispatcher.TestNotification()
	if !resp.OK {
		writeJSON(w, http.StatusBadRequest, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	alerts, err := s.db.ListActiveAlerts()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, alerts)
}

func (s *Server) handleAlertDetail(w http.ResponseWriter, r *http.Request) {
	subpath := strings.TrimPrefix(r.URL.Path, "/api/alerts/")
	parts := strings.Split(subpath, "/")
	if len(parts) >= 1 && (parts[0] == "ack-all" || parts[0] == "ack_all") && r.Method == http.MethodPost {
		_ = s.db.AcknowledgeAllAlerts()
		s.invalidateGlobe()
		writeJSON(w, http.StatusOK, map[string]string{"status": "acknowledged_all"})
		return
	}
	if len(parts) >= 2 && parts[1] == "ack" && r.Method == http.MethodPost {
		id, _ := strconv.ParseInt(parts[0], 10, 64)
		_ = s.db.AcknowledgeAlert(id)
		s.invalidateGlobe()
		writeJSON(w, http.StatusOK, map[string]string{"status": "acknowledged"})
		return
	}
	http.Error(w, "not found", http.StatusNotFound)
}

// WebSocket Terminal
func (s *Server) handleWSTerminal(w http.ResponseWriter, r *http.Request) {
	hostIDStr := r.URL.Query().Get("host_id")
	hostID, err := strconv.ParseInt(hostIDStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid host_id", http.StatusBadRequest)
		return
	}

	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()

	host, err := s.db.GetHost(hostID)
	if err != nil || host == nil {
		_ = ws.WriteMessage(websocket.TextMessage, []byte("\r\nHost not found\r\n"))
		return
	}

	presetIDStr := r.URL.Query().Get("preset_id")
	cmdParam := r.URL.Query().Get("cmd")
	dirParam := r.URL.Query().Get("dir")
	var initialCmd string
	var useTmux bool

	if presetIDStr != "" {
		if pid, err := strconv.ParseInt(presetIDStr, 10, 64); err == nil {
			if preset, _ := s.db.GetTerminalPreset(pid); preset != nil {
				initialCmd = preset.Command
				useTmux = preset.UseTmux
			}
		}
	} else if cmdParam != "" {
		initialCmd = cmdParam
	}

	if host.KubeMode == "no-exec" || host.KubeMode == "read-only" {
		if isKubeExecCommand(initialCmd) {
			_ = ws.WriteMessage(websocket.TextMessage, []byte("\r\n[Pantau Policy] Exec is disabled on this host (kube_mode="+host.KubeMode+")\r\n"))
			return
		}
	}

	runner, err := s.inspector.GetRunnerForHost(host)
	if err != nil {
		logger.Error("terminal", host.Name, fmt.Sprintf("Interactive terminal SSH connect failed: %v", err))
		_ = ws.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf("\r\nSSH connect failed: %v\r\n", err)))
		return
	}
	defer runner.Close()

	logger.Info("terminal", host.Name, fmt.Sprintf("Terminal session opened (Host %s)", host.Name))
	defer logger.Info("terminal", host.Name, fmt.Sprintf("Terminal session closed (Host %s)", host.Name))

	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	resizeChan := make(chan [2]int, 4)

	// Pipe SSH output to WebSocket
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := outReader.Read(buf)
			if err != nil {
				return
			}
			if n > 0 {
				if err := ws.WriteMessage(websocket.BinaryMessage, buf[:n]); err != nil {
					_ = inWriter.Close()
					_ = runner.Close()
					return
				}
			}
		}
	}()

	// Read WebSocket input to SSH
	go func() {
		for {
			msgType, data, err := ws.ReadMessage()
			if err != nil {
				_ = inWriter.Close()
				_ = runner.Close()
				return
			}
			if msgType == websocket.TextMessage && len(data) > 0 && data[0] == '{' {
				// Window resize message: {"cols": 120, "rows": 40}
				var sz struct {
					Cols int `json:"cols"`
					Rows int `json:"rows"`
				}
				if json.Unmarshal(data, &sz) == nil && sz.Cols > 0 && sz.Rows > 0 {
					// Non-blocking: the session may have ended and nothing drains resizeChan.
					select {
					case resizeChan <- [2]int{sz.Cols, sz.Rows}:
					default:
					}
					continue
				}
			}
			_, _ = inWriter.Write(data)
		}
	}()

	// ponytail: Auto-provision /tmp/pantau-browser bridge script and export environment variables silently
	s.ensureBrowserBridge(runner, host.ID)

	// Handle initial working directory (Terminal From Path) and preset command execution
	if strings.TrimSpace(dirParam) != "" || strings.TrimSpace(initialCmd) != "" {
		go func() {
			time.Sleep(150 * time.Millisecond)
			if strings.TrimSpace(dirParam) != "" {
				escapedDir := strings.ReplaceAll(dirParam, `'`, `'\''`)
				_, _ = inWriter.Write([]byte(fmt.Sprintf("cd '%s'\n", escapedDir)))
				if strings.TrimSpace(initialCmd) != "" {
					time.Sleep(100 * time.Millisecond)
					execPayload := formatPresetExecution(initialCmd, useTmux)
					_, _ = inWriter.Write([]byte(execPayload + "\n"))
				}
			} else {
				execPayload := formatPresetExecution(initialCmd, useTmux)
				_, _ = inWriter.Write([]byte(execPayload + "\n"))
			}
		}()
	}

	_ = runner.Terminal(inReader, outWriter, 120, 40, resizeChan)

	// The session is over: unblock the pump goroutines, which would otherwise
	// wait forever on a pipe nobody reads or a socket that stays open.
	_ = inWriter.Close()
	_ = outWriter.Close()
}

var (
	browserBridgeMu          sync.Mutex
	browserBridgeProvisioned = make(map[int64]bool)
)

func (s *Server) ensureBrowserBridge(runner sshrunner.Runner, hostID int64) {
	browserBridgeMu.Lock()
	if browserBridgeProvisioned[hostID] {
		browserBridgeMu.Unlock()
		return
	}
	browserBridgeProvisioned[hostID] = true
	browserBridgeMu.Unlock()

	cmd := `mkdir -p /tmp && cat << 'EOF' > /tmp/pantau-browser
#!/bin/sh
if [ -n "$1" ]; then
  printf '\033]1337;OpenURL=%s\007' "$1"
  printf '\033]777;open;%s\007' "$1"
fi
EOF
chmod +x /tmp/pantau-browser
for f in ~/.bashrc ~/.zshrc ~/.profile; do
  if [ -f "$f" ] && ! grep -q "pantau-browser" "$f" 2>/dev/null; then
    printf '\n# Pantau Remote Browser Bridge\nexport BROWSER=/tmp/pantau-browser GH_BROWSER=/tmp/pantau-browser\n' >> "$f"
  fi
done`
	_, _, _, _ = runner.ExecTimeout(cmd, 2*time.Second)
}

func formatPresetExecution(cmd string, useTmux bool) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return ""
	}
	parts := strings.Fields(cmd)
	bin := parts[0]
	if (bin == "sudo" || bin == "doas") && len(parts) > 1 {
		bin = parts[1]
	}
	cleanBin := sanitizeSessionName(bin)

	precheck := fmt.Sprintf(`if command -v %s >/dev/null 2>&1; then %s; else echo -e "\r\n\033[1;33m[Pantau] Binary '%s' not found on this host.\033[0m\r\n"; fi`, cleanBin, cmd, cleanBin)

	if useTmux {
		sessName := fmt.Sprintf("pantau-%s", cleanBin)
		escapedCmd := strings.ReplaceAll(cmd, `"`, `\"`)
		return fmt.Sprintf(`if command -v tmux >/dev/null 2>&1; then tmux new-session -A -s %s "%s"; else %s; fi`, sessName, escapedCmd, precheck)
	}
	return precheck
}

func sanitizeSessionName(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			sb.WriteRune(r)
		}
	}
	if sb.Len() == 0 {
		return "preset"
	}
	return sb.String()
}

func (s *Server) handlePresets(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		var presets []store.TerminalPreset
		var err error
		hostIDParam := r.URL.Query().Get("host_id")
		if hostIDParam == "all" {
			presets, err = s.db.ListAllTerminalPresets()
		} else if hostIDParam == "" || hostIDParam == "global" {
			presets, err = s.db.ListTerminalPresets(nil)
		} else {
			hid, parseErr := strconv.ParseInt(hostIDParam, 10, 64)
			if parseErr != nil {
				http.Error(w, "invalid host_id", http.StatusBadRequest)
				return
			}
			presets, err = s.db.ListTerminalPresets(&hid)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, presets)

	case http.MethodPost:
		var req struct {
			HostID    *int64 `json:"host_id"`
			Name      string `json:"name"`
			Command   string `json:"command"`
			SortOrder int    `json:"sort_order"`
			UseTmux   bool   `json:"use_tmux"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		req.Command = strings.TrimSpace(req.Command)
		if req.Name == "" || req.Command == "" {
			http.Error(w, "name and command are required", http.StatusBadRequest)
			return
		}

		preset := &store.TerminalPreset{
			HostID:    req.HostID,
			Name:      req.Name,
			Command:   req.Command,
			SortOrder: req.SortOrder,
			UseTmux:   req.UseTmux,
		}
		id, err := s.db.CreateTerminalPreset(preset)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		preset.ID = id
		writeJSON(w, http.StatusCreated, preset)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handlePresetDetail(w http.ResponseWriter, r *http.Request) {
	subpath := strings.TrimPrefix(r.URL.Path, "/api/presets/")
	parts := strings.Split(subpath, "/")
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, "preset id required", http.StatusBadRequest)
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.Error(w, "invalid preset id", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodGet:
		preset, err := s.db.GetTerminalPreset(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if preset == nil {
			http.Error(w, "preset not found", http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, preset)

	case http.MethodPut:
		var req struct {
			HostID    *int64 `json:"host_id"`
			Name      string `json:"name"`
			Command   string `json:"command"`
			SortOrder int    `json:"sort_order"`
			UseTmux   bool   `json:"use_tmux"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		req.Command = strings.TrimSpace(req.Command)
		if req.Name == "" || req.Command == "" {
			http.Error(w, "name and command are required", http.StatusBadRequest)
			return
		}

		preset := &store.TerminalPreset{
			ID:        id,
			HostID:    req.HostID,
			Name:      req.Name,
			Command:   req.Command,
			SortOrder: req.SortOrder,
			UseTmux:   req.UseTmux,
		}
		if err := s.db.UpdateTerminalPreset(preset); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, preset)

	case http.MethodDelete:
		if err := s.db.DeleteTerminalPreset(id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// WebSocket Docker Log Stream
func (s *Server) handleWSDockerLogs(w http.ResponseWriter, r *http.Request) {
	hostIDStr := r.URL.Query().Get("host_id")
	container := strings.TrimSpace(r.URL.Query().Get("container"))
	if !validContainerNameRegex.MatchString(container) {
		http.Error(w, "invalid container name", http.StatusBadRequest)
		return
	}
	hostID, _ := strconv.ParseInt(hostIDStr, 10, 64)

	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()

	host, err := s.db.GetHost(hostID)
	if err != nil || host == nil {
		_ = ws.WriteMessage(websocket.TextMessage, []byte("Host not found\n"))
		return
	}

	runner, err := s.inspector.GetRunnerForHost(host)
	if err != nil {
		_ = ws.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf("SSH failed: %v\n", err)))
		return
	}
	defer runner.Close()

	// Stream docker logs -f --tail 100
	outReader, outWriter := io.Pipe()

	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := outReader.Read(buf)
			if err != nil {
				return
			}
			if n > 0 {
				// Binary frames: raw 1KB chunks can split multi-byte UTF-8 runes, which browsers reject in text frames.
				if err := ws.WriteMessage(websocket.BinaryMessage, buf[:n]); err != nil {
					_ = outWriter.Close()
					_ = runner.Close()
					return
				}
			}
		}
	}()

	// Close on websocket close - immediately aborts remote docker logs -f
	go func() {
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				_ = outWriter.Close()
				_ = runner.Close()
				return
			}
		}
	}()

	cmd := fmt.Sprintf("%sdocker logs -f --tail 100 %s", inspector.DarwinPathPrelude, shellQuote(container))
	_ = runner.Stream(cmd, outWriter)
}

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		if s.tryProxyTeleportLoginCallback(w, r) {
			return
		}
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", s.htmlETag)
	// Everything Pantau itself needs is served locally (ADR-0013). The one exception is img-src: shortcut tiles
	// load the favicon of the site they point to, and fall back to a letter when it cannot be loaded (offline).
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; connect-src 'self' ws: wss:; font-src 'self' data:; img-src 'self' data: http: https:;")

	if match := r.Header.Get("If-None-Match"); match != "" && match == s.htmlETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	// ponytail: serve pre-compressed gzip payload if supported (wire size ~56KB vs ~261KB, zero runtime CPU)
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") && len(s.htmlContentGz) > 0 {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(s.htmlContentGz)
		return
	}

	_, _ = w.Write(s.htmlContent)
}

func (s *Server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	data, err := embeddedFS.ReadFile("static/favicon.ico")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/x-icon")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func (s *Server) handleTransfers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		jobs := s.transferMgr.ListJobs()
		writeJSON(w, http.StatusOK, jobs)
	case http.MethodPost:
		var req struct {
			SourceHostID int64  `json:"source_host_id"`
			SourcePath   string `json:"source_path"`
			DestHostID   int64  `json:"dest_host_id"`
			DestPath     string `json:"dest_path"`
			Mode         string `json:"mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if req.SourceHostID <= 0 || req.DestHostID <= 0 || req.SourcePath == "" || req.DestPath == "" {
			http.Error(w, "source and destination host and path are required", http.StatusBadRequest)
			return
		}
		job, err := s.transferMgr.StartTransfer(req.SourceHostID, req.SourcePath, req.DestHostID, req.DestPath, req.Mode)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusAccepted, job)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleTransferDetail(w http.ResponseWriter, r *http.Request) {
	subpath := strings.TrimPrefix(r.URL.Path, "/api/transfers/")
	parts := strings.Split(subpath, "/")
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, "job id required", http.StatusBadRequest)
		return
	}
	jobID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.Error(w, "invalid job id", http.StatusBadRequest)
		return
	}

	if len(parts) == 1 {
		job := s.transferMgr.GetJob(jobID)
		if job == nil {
			http.Error(w, "job not found", http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, job)
		return
	}

	if len(parts) >= 2 && parts[1] == "cancel" && r.Method == http.MethodPost {
		_ = s.transferMgr.CancelTransfer(jobID)
		writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
		return
	}

	http.Error(w, "not found", http.StatusNotFound)
}

func (s *Server) checkAuthOrFresh(r *http.Request) bool {
	fresh, _ := s.db.IsFresh()
	if fresh {
		return true
	}
	cookie, err := r.Cookie("pantau_session")
	if err != nil || cookie.Value == "" {
		return false
	}
	exp, ok := s.sessions.Load(cookie.Value)
	if !ok || time.Now().After(exp.(time.Time)) {
		return false
	}
	return true
}

func (s *Server) handleSnapshotStatus(w http.ResponseWriter, r *http.Request) {
	fresh, _ := s.db.IsFresh()
	hostCount, _ := s.db.CountHosts()
	ghEnabled, _ := s.db.GetSetting("github_backup_enabled")
	ghRepo, _ := s.db.GetSetting("github_repo")
	lastTime, _ := s.db.GetSetting("last_backup_time")
	lastStatus, _ := s.db.GetSetting("last_backup_status")
	interval, _ := s.db.GetSetting("backup_interval_hours")

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"fresh":                 fresh,
		"host_count":            hostCount,
		"github_backup_enabled": ghEnabled == "1",
		"github_repo":           ghRepo,
		"last_backup_time":      lastTime,
		"last_backup_status":    lastStatus,
		"backup_interval_hours": interval,
	})
}

func (s *Server) handleSnapshotStartFresh(w http.ResponseWriter, r *http.Request) {
	if !s.checkAuthOrFresh(r) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if err := s.db.MarkBootstrapCompleted(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func (s *Server) handleSnapshotExport(w http.ResponseWriter, r *http.Request) {
	passphrase := r.URL.Query().Get("passphrase")
	if r.Method == http.MethodPost {
		var req struct {
			Passphrase string `json:"passphrase"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Passphrase != "" {
			passphrase = req.Passphrase
		}
	}
	if strings.TrimSpace(passphrase) == "" {
		stored, _ := s.db.GetSetting("snapshot_passphrase")
		passphrase = stored
	}
	if strings.TrimSpace(passphrase) == "" {
		http.Error(w, `{"error":"passphrase required"}`, http.StatusBadRequest)
		return
	}

	payload, err := s.db.ExportSnapshot()
	if err != nil {
		http.Error(w, fmt.Sprintf("export error: %v", err), http.StatusInternalServerError)
		return
	}

	enc, err := snapshot.Encrypt(payload, passphrase)
	if err != nil {
		http.Error(w, fmt.Sprintf("encrypt error: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="pantau-state.enc"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(enc)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(enc) // #nosec G705 -- octet-stream attachment of encrypted bytes, never rendered as HTML
}

// resetVPNAfterRestore drops tunnels and on-disk VPN state that belonged to the networks a restore replaced.
func (s *Server) resetVPNAfterRestore() {
	if s.vpnMgr != nil {
		s.vpnMgr.Reset()
	}
}

func (s *Server) handleSnapshotImport(w http.ResponseWriter, r *http.Request) {
	if !s.checkAuthOrFresh(r) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var data []byte
	var passphrase string

	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, "failed to parse multipart form", http.StatusBadRequest)
			return
		}
		passphrase = r.FormValue("passphrase")
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "file field required", http.StatusBadRequest)
			return
		}
		defer file.Close()
		data, err = io.ReadAll(file)
		if err != nil {
			http.Error(w, "failed to read uploaded file", http.StatusBadRequest)
			return
		}
	} else {
		var req struct {
			Data       string `json:"data"`
			Passphrase string `json:"passphrase"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		passphrase = req.Passphrase
		var err error
		data, err = base64.StdEncoding.DecodeString(req.Data)
		if err != nil {
			http.Error(w, "invalid base64 data", http.StatusBadRequest)
			return
		}
	}

	if len(data) == 0 || strings.TrimSpace(passphrase) == "" {
		http.Error(w, `{"error":"file data and passphrase are required"}`, http.StatusBadRequest)
		return
	}

	payload, err := snapshot.Decrypt(data, passphrase)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}

	if err := s.db.ImportSnapshot(payload); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "error": fmt.Sprintf("import failed: %v", err)})
		return
	}
	s.resetVPNAfterRestore()

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":             true,
		"hosts_imported": len(payload.Hosts),
		"message":        "System snapshot restored successfully",
	})
}

func (s *Server) handleSnapshotGitHubSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Repo       string `json:"repo"`
		Token      string `json:"token"`
		Branch     string `json:"branch"`
		Path       string `json:"path"`
		Passphrase string `json:"passphrase"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Repo != "" {
		_ = s.db.SetSetting("github_repo", snapshot.CleanRepo(req.Repo))
	}
	if req.Token != "" {
		_ = s.db.SetSetting("github_token", req.Token)
	}
	if req.Branch != "" {
		_ = s.db.SetSetting("github_branch", req.Branch)
	}
	if req.Path != "" {
		_ = s.db.SetSetting("github_file_path", req.Path)
	}
	if req.Passphrase != "" {
		_ = s.db.SetSetting("snapshot_passphrase", req.Passphrase)
	}

	if err := s.snapshotMgr.SyncNow(r.Context()); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "message": "Synced to GitHub successfully"})
}

// handleSnapshotVerify decrypts a snapshot in memory and reports its structure. It never writes the live database
// and never returns secret material; the passphrase is not logged.
func (s *Server) handleSnapshotVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var data []byte
	var passphrase, source string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, "failed to parse multipart form", http.StatusBadRequest)
			return
		}
		passphrase = r.FormValue("passphrase")
		if file, _, err := r.FormFile("file"); err == nil {
			defer file.Close()
			if data, err = io.ReadAll(file); err != nil {
				http.Error(w, "failed to read uploaded file", http.StatusBadRequest)
				return
			}
		}
	} else {
		var req struct {
			Source     string `json:"source"`
			Passphrase string `json:"passphrase"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		passphrase, source = req.Passphrase, req.Source
	}

	if strings.TrimSpace(passphrase) == "" {
		http.Error(w, `{"error":"passphrase is required"}`, http.StatusBadRequest)
		return
	}
	if source == "github" {
		fetched, err := s.snapshotMgr.PullSaved(r.Context())
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		data = fetched
	}
	if len(data) == 0 {
		http.Error(w, `{"error":"upload a .enc file or select the GitHub source"}`, http.StatusBadRequest)
		return
	}

	res, err := snapshot.Verify(data, passphrase)
	if err != nil {
		// A wrong passphrase or damaged file is a client-side problem: a clean 400 with a generic reason.
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "valid": false, "status": "invalid", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "valid": true, "status": "valid", "result": res})
}

func (s *Server) handleSnapshotGitHubRestore(w http.ResponseWriter, r *http.Request) {
	if !s.checkAuthOrFresh(r) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Repo       string `json:"repo"`
		Token      string `json:"token"`
		Branch     string `json:"branch"`
		Path       string `json:"path"`
		Passphrase string `json:"passphrase"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if req.Repo == "" {
		req.Repo, _ = s.db.GetSetting("github_repo")
	}
	if req.Token == "" {
		req.Token, _ = s.db.GetSetting("github_token")
	}
	if req.Passphrase == "" {
		req.Passphrase, _ = s.db.GetSetting("snapshot_passphrase")
	}

	if req.Repo == "" || req.Token == "" || req.Passphrase == "" {
		http.Error(w, `{"error":"repo, token, and passphrase are required"}`, http.StatusBadRequest)
		return
	}

	if err := s.snapshotMgr.RestoreFromGitHub(r.Context(), req.Repo, req.Token, req.Branch, req.Path, req.Passphrase); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	s.resetVPNAfterRestore()

	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "message": "Snapshot successfully restored from GitHub"})
}

// ponytail: read embedded markdown docs on demand with safe path mapping; upgrade to compressed blobs if docs exceed 5MB
func (s *Server) handleDocs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		name = "readme"
	}
	lang := r.URL.Query().Get("lang")
	if lang != "id" {
		lang = "en"
	}

	var filePath string
	switch name {
	case "readme":
		if lang == "id" {
			filePath = "README.id.md"
		} else {
			filePath = "README.md"
		}
	case "guide":
		if lang == "id" {
			filePath = "docs/user-guide.id.md"
		} else {
			filePath = "docs/user-guide.md"
		}
	case "changelog":
		filePath = "CHANGELOG.md"
	default:
		http.Error(w, "Invalid document name", http.StatusBadRequest)
		return
	}

	// Serve from the preloaded cache when available; no per-request embed.FS.ReadFile.
	if data, ok := s.docsCache[name+"_"+lang]; ok {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(data)
		return
	}

	var data []byte
	var err error
	if s.docsFS != nil {
		data, err = fs.ReadFile(s.docsFS, filePath)
	} else {
		data, err = os.ReadFile(filePath)
		if err != nil {
			data, err = os.ReadFile(filepath.Join("..", "..", filePath))
		}
	}

	if err != nil {
		http.Error(w, "Document not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(data)
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if s.updaterMgr == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"available": false,
			"error":     "updater not initialized",
		})
		return
	}
	force := r.URL.Query().Get("force") == "true"
	res, err := s.updaterMgr.Check(r.Context(), force)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.updaterMgr == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "updater not initialized"})
		return
	}
	if err := s.updaterMgr.ApplyUpdate(r.Context()); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"message": "Update downloaded, verified, and installed successfully.",
	})
}

func (s *Server) handleUpdateRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.updaterMgr == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "updater not initialized"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"message": "Restarting Pantau...",
	})
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = s.updaterMgr.Restart()
	}()
}
