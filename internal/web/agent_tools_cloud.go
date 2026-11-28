package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// cloudTools are read-only: they list a Cloud Account's VMs and never create, change or delete anything.
var cloudTools = []agentTool{
	{Name: "cloud_discover_instances",
		Description: "List the VMs of a Cloud Account (GCP or AWS): provider instance ID, name, region and zone, type, state, IPs, and whether Pantau already manages each one. Read-only. Use it to see the source VMs (GCP) or the target VMs (AWS) of a migration.",
		InputSchema: schema([]string{"account_id"}, map[string]interface{}{
			"account_id": map[string]interface{}{"type": "integer", "description": "Cloud Account ID from the cloud accounts list"},
			"region":     str,
		}),
		run: toolCloudDiscoverInstances},
}

func init() { agentTools = append(agentTools, cloudTools...) }

func toolCloudDiscoverInstances(s *Server, r *http.Request, args map[string]interface{}) (string, error) {
	f, ok := args["account_id"].(float64)
	if !ok || f <= 0 {
		return "", fmt.Errorf("account_id is required")
	}
	acct, err := s.db.GetTFCloudAccount(int64(f))
	if err != nil {
		return "", err
	}
	if acct == nil {
		return "", fmt.Errorf("cloud account %d not found", int64(f))
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	vms, _, _, err := s.listCloudVMs(ctx, acct, strings.TrimSpace(argStr(args, "region")), false)
	if err != nil {
		return "", err
	}
	hosts, err := s.db.ListHosts()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	tsvLine(&b, "instance_id", "name", "provider", "region", "zone", "instance_type", "state", "private_ip", "public_ip", "status", "host_id")
	for _, d := range matchCloudVMs(vms, hosts) {
		tsvLine(&b, d.InstanceID, d.Name, d.Provider, d.Region, d.Zone, d.Type, d.State, d.PrivateIP, d.PublicIP, d.Status, d.HostID)
	}
	return b.String(), nil
}
