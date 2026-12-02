package globe

import (
	"strconv"
	"strings"
	"time"

	"pantau/internal/store"
)

// KubeNode is one node of a kubeconfig/Teleport cluster as the background poller last saw it.
// Status is already normalized to healthy, degraded, down or unknown.
type KubeNode struct {
	Name   string
	Status string
	Roles  string
	IP     string // ExternalIP when the node has one, else InternalIP
	Region string // topology.kubernetes.io/region
	Zone   string
	CPUPct float64
	MemPct float64
}

type regionPoint struct {
	lat, lon float64
	city     string
}

// cloudRegions places a node by its topology region label. The label is declared by the cloud, so it beats a GeoIP
// guess (cloud IPs often geolocate to the provider's headquarters) and needs no network call.
// shortcut: common AWS/GCP/Azure/Tencent regions only; a region missing here falls back to GeoIP, then the gateway.
var cloudRegions = map[string]regionPoint{
	// AWS
	"us-east-1": {38.9, -77.4, "N. Virginia"}, "us-east-2": {40.0, -83.0, "Ohio"},
	"us-west-1": {37.4, -121.9, "N. California"}, "us-west-2": {45.8, -119.7, "Oregon"},
	"ca-central-1": {45.5, -73.6, "Montreal"}, "sa-east-1": {-23.5, -46.6, "São Paulo"},
	"eu-west-1": {53.3, -6.3, "Dublin"}, "eu-west-2": {51.5, -0.1, "London"}, "eu-west-3": {48.9, 2.35, "Paris"},
	"eu-central-1": {50.1, 8.7, "Frankfurt"}, "eu-north-1": {59.3, 18.1, "Stockholm"},
	"ap-south-1": {19.1, 72.9, "Mumbai"}, "ap-southeast-1": {1.35, 103.8, "Singapore"},
	"ap-southeast-2": {-33.9, 151.2, "Sydney"}, "ap-southeast-3": {-6.2, 106.8, "Jakarta"},
	"ap-southeast-5": {3.1, 101.7, "Kuala Lumpur"}, "ap-northeast-1": {35.7, 139.7, "Tokyo"},
	"ap-northeast-2": {37.6, 127.0, "Seoul"}, "ap-northeast-3": {34.7, 135.5, "Osaka"},
	"ap-east-1": {22.3, 114.2, "Hong Kong"}, "me-south-1": {26.1, 50.6, "Bahrain"}, "af-south-1": {-33.9, 18.4, "Cape Town"},
	// GCP
	"us-central1": {41.3, -95.9, "Iowa"}, "us-east1": {33.2, -80.0, "South Carolina"}, "us-east4": {39.0, -77.5, "N. Virginia"},
	"us-west1": {45.6, -121.2, "Oregon"}, "europe-west1": {50.4, 3.8, "Belgium"}, "europe-west2": {51.5, -0.1, "London"},
	"europe-west3": {50.1, 8.7, "Frankfurt"}, "europe-west4": {53.4, 6.8, "Netherlands"},
	"asia-southeast1": {1.35, 103.8, "Singapore"}, "asia-southeast2": {-6.2, 106.8, "Jakarta"},
	"asia-east1": {24.1, 120.5, "Taiwan"}, "asia-east2": {22.3, 114.2, "Hong Kong"},
	"asia-northeast1": {35.7, 139.7, "Tokyo"}, "asia-northeast3": {37.6, 127.0, "Seoul"},
	"asia-south1": {19.1, 72.9, "Mumbai"}, "australia-southeast1": {-33.9, 151.2, "Sydney"},
	// Azure
	"eastus": {37.4, -79.0, "Virginia"}, "westus2": {47.2, -119.9, "Washington"}, "westeurope": {52.4, 4.9, "Netherlands"},
	"northeurope": {53.3, -6.3, "Ireland"}, "southeastasia": {1.35, 103.8, "Singapore"}, "eastasia": {22.3, 114.2, "Hong Kong"},
	"japaneast": {35.7, 139.7, "Tokyo"}, "australiaeast": {-33.9, 151.2, "Sydney"}, "indonesiacentral": {-6.2, 106.8, "Jakarta"},
	// Tencent Cloud
	"ap-jakarta": {-6.2, 106.8, "Jakarta"}, "ap-singapore": {1.35, 103.8, "Singapore"}, "ap-bangkok": {13.75, 100.5, "Bangkok"},
	"ap-hongkong": {22.3, 114.2, "Hong Kong"}, "ap-tokyo": {35.7, 139.7, "Tokyo"}, "ap-seoul": {37.6, 127.0, "Seoul"},
	"ap-mumbai": {19.1, 72.9, "Mumbai"}, "ap-guangzhou": {23.1, 113.3, "Guangzhou"}, "ap-shanghai": {31.2, 121.5, "Shanghai"},
	"ap-beijing": {39.9, 116.4, "Beijing"}, "na-siliconvalley": {37.4, -122.0, "Silicon Valley"},
	"na-ashburn": {39.0, -77.5, "Ashburn"}, "eu-frankfurt": {50.1, 8.7, "Frankfurt"},
}

// KnownRegion reports whether a region label positions a node without a GeoIP lookup.
func KnownRegion(region string) bool {
	_, ok := cloudRegions[strings.ToLower(strings.TrimSpace(region))]
	return ok
}

// kubeClusterNodes builds the cluster marker and one pin per node, with a k8s link from the marker to each node.
// The marker sits at its first located node so a cluster shows up where it runs instead of on the gateway.
func kubeClusterNodes(s Store, c store.KubeCluster, nodes []KubeNode, now time.Time) ([]Node, []Link) {
	cid := strconv.FormatInt(c.ID, 10)
	marker := Node{
		ID: "kube:" + cid, Name: c.Name, Kind: "kube",
		Status: "unknown", GeoSource: "gateway", IP: c.Server,
	}
	out := make([]Node, 0, len(nodes)+1)
	links := make([]Link, 0, len(nodes))
	worst := "healthy"
	for _, kn := range nodes {
		n := kubeNodePin(s, cid, kn, now)
		if marker.GeoSource == "gateway" && n.GeoSource != "gateway" {
			marker.Lat, marker.Lon, marker.City, marker.Region, marker.CountryCode = n.Lat, n.Lon, n.City, n.Region, n.CountryCode
			marker.GeoSource = n.GeoSource
		}
		worst = combinedStatus(worst, n.Status)
		out = append(out, n)
		links = append(links, Link{
			ID: "k8s-node-" + cid + "-" + kn.Name, SourceID: marker.ID, TargetID: n.ID,
			Type: "k8s", Label: "Cluster node", Bidirectional: true,
			Status: flowStatus(n.Status), Active: n.Status != "down",
		})
	}
	if len(nodes) > 0 {
		marker.Status = worst
	}
	return append([]Node{marker}, out...), links
}

func kubeNodePin(s Store, cid string, kn KubeNode, now time.Time) Node {
	n := Node{
		ID: "kubenode:" + cid + ":" + kn.Name, Name: kn.Name, Kind: "kube-node",
		IP: kn.IP, Status: normalizeStatus(kn.Status), GroupID: kn.Roles,
		CPUPct: kn.CPUPct, MemPct: kn.MemPct, Region: kn.Region, GeoSource: "gateway",
	}
	if p, ok := cloudRegions[strings.ToLower(strings.TrimSpace(kn.Region))]; ok {
		n.Lat, n.Lon, n.City, n.GeoSource = p.lat, p.lon, p.city, "region"
		if kn.Zone != "" {
			n.Region = kn.Zone
		}
		return n
	}
	if kn.IP != "" {
		if e, _, err := s.GetGeoIP(kn.IP, now); err == nil && e != nil && (e.Lat != 0 || e.Lon != 0) {
			n.Lat, n.Lon, n.City, n.CountryCode, n.ASNOrg, n.GeoSource = e.Lat, e.Lon, e.City, e.CountryCode, e.ASNOrg, e.Source
			if n.Region == "" {
				n.Region = e.Region
			}
			return n
		}
	}
	n.City = "Pantau Gateway"
	return n
}
