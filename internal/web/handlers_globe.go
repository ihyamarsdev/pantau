package web

// GET /api/network-radar/globe — the geo-located node/flow payload for the 3D
// Globe Network Radar (ADR 0090). No SSH or vendor API call happens here; the
// payload comes from a short-lived in-memory cache over stored inventory.

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"pantau/internal/globe"
	"pantau/internal/inspector"
	"pantau/internal/logger"
	"pantau/internal/store"
)

const globeCacheTTL = 20 * time.Second

func (s *Server) handleGlobe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.globeCache == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "globe unavailable"})
		return
	}
	g, err := s.globeCache.Get(time.Now())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, g)
}

// StartGeoResolver runs the background GeoIP resolver once at startup and then
// on a slow ticker. It never blocks the HTTP read path; failures are logged and
// retried on the next tick. Cancellable via ctx (main.go owns the lifetime).
func (s *Server) StartGeoResolver(ctx context.Context) {
	if s.geoResolver == nil {
		return
	}
	go func() {
		_ = s.geoResolver.ResolveGateway(ctx)
		_ = s.geoResolver.RunOnce(ctx)
		s.invalidateGlobe()
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = s.geoResolver.ResolveGateway(ctx)
				if err := s.geoResolver.RunOnce(ctx); err != nil {
					logger.Warn("globe", "", "GeoIP refresh failed: "+err.Error())
				}
				s.invalidateGlobe()
			}
		}
	}()
}

const kubeNodePollInterval = 5 * time.Minute

// StartKubeNodePoller fetches the nodes of every kubeconfig/Teleport cluster in the background and hands them to
// the globe cache, so the Hosts globe shows where each cluster's nodes run. The globe read path never calls a cluster.
func (s *Server) StartKubeNodePoller(ctx context.Context) {
	if s.globeCache == nil || s.inspector == nil {
		return
	}
	go func() {
		prev := map[int64][]globe.KubeNode{}
		ticker := time.NewTicker(kubeNodePollInterval)
		defer ticker.Stop()
		for {
			prev = s.pollKubeNodes(ctx, prev)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (s *Server) pollKubeNodes(ctx context.Context, prev map[int64][]globe.KubeNode) map[int64][]globe.KubeNode {
	clusters, err := s.db.ListKubeClusters()
	if err != nil {
		return prev
	}
	next := make(map[int64][]globe.KubeNode, len(clusters))
	for _, c := range clusters {
		if ctx.Err() != nil {
			return prev
		}
		nodes, err := s.inspector.KubeNodes(inspector.KubeClusterTarget(c.ID))
		if err != nil {
			// Unreachable this round: keep the last known nodes but stop claiming they are healthy.
			for _, n := range prev[c.ID] {
				n.Status = "unknown"
				next[c.ID] = append(next[c.ID], n)
			}
			continue
		}
		for _, n := range nodes {
			kn := globeKubeNode(n)
			if s.geoResolver != nil && kn.IP == n.ExternalIP && kn.IP != "" && !globe.KnownRegion(kn.Region) {
				s.geoResolver.ResolveIP(ctx, kn.IP) // fills the GeoIP cache the builder reads; private IPs are skipped
			}
			next[c.ID] = append(next[c.ID], kn)
		}
	}
	s.globeCache.SetKubeNodes(next)
	return next
}

func globeKubeNode(n inspector.KubeNode) globe.KubeNode {
	status := "unknown"
	switch {
	case n.Status == "NotReady":
		status = "down"
	case n.Status == "Ready" && n.Unschedulable:
		status = "degraded"
	case n.Status == "Ready":
		status = "healthy"
	}
	kn := globe.KubeNode{
		Name: n.Name, Status: status, Roles: n.Roles, IP: cmp.Or(n.ExternalIP, n.InternalIP),
		Region: n.Region, Zone: n.Zone,
	}
	if n.CPUPercent != nil {
		kn.CPUPct = *n.CPUPercent
	}
	if n.MemoryPercent != nil {
		kn.MemPct = *n.MemoryPercent
	}
	return kn
}

func (s *Server) invalidateGlobe() {
	if s.globeCache != nil {
		s.globeCache.Invalidate()
	}
}

// resolveHostGeo kicks off a background GeoIP resolution for a newly added or relocated host so its pin reflects
// the current public IP promptly instead of waiting for the next 6-hourly tick. It never blocks the write response
// and never calls an external provider for private IPs or manual overrides (the resolver enforces both). The globe
// cache is invalidated when the lookup finishes so the next GET shows the fresh pin.
func (s *Server) resolveHostGeo(h store.Host) {
	if s.geoResolver == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.geoResolver.ResolveHost(ctx, h)
		s.invalidateGlobe()
	}()
}

// POST /api/network-radar/globe/geo sets the manual geo override for a host or the gateway.
// Body: {id, lat, lon, label, region}. ID 0 sets the Pantau Gateway override.
func (s *Server) handleGlobeSetGeo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID     int64   `json:"id"`
		Lat    float64 `json:"lat"`
		Lon    float64 `json:"lon"`
		Region string  `json:"region"`
		Label  string  `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	if req.Lat < -90 || req.Lat > 90 || req.Lon < -180 || req.Lon > 180 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid coordinates"})
		return
	}
	// ID 0 overrides the Pantau Gateway itself.
	if req.ID == 0 {
		entry := store.GeoIPEntry{
			IP: "gateway", Lat: req.Lat, Lon: req.Lon,
			Region: req.Region, City: req.Label, Source: "manual",
		}
		if err := s.db.UpsertGeoIP(entry, time.Now()); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		s.invalidateGlobe()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	host, err := s.db.GetHost(req.ID)
	if err != nil || host == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "host not found"})
		return
	}
	if err := s.db.UpdateHostGeo(req.ID, req.Lat, req.Lon, req.Region, req.Label); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.invalidateGlobe()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
