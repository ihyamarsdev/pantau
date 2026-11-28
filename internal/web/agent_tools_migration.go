package web

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// migrationTools are read-only: the agent can compare the hosts of a migration item, and the stored result is not touched.
var migrationTools = []agentTool{
	{Name: "migration_check_parity",
		Description: "Compare the source and target hosts of a migration item: capacity, active services, listening ports, running containers, manual packages and vault env drift on the target. Returns the verdict and the findings. Read-only: nothing is stored or changed.",
		InputSchema: schema([]string{"item_id"}, map[string]interface{}{
			"item_id": map[string]interface{}{"type": "integer", "description": "Migration item ID from the migrations board"},
		}),
		run: toolMigrationCheckParity},
}

func init() { agentTools = append(agentTools, migrationTools...) }

func toolMigrationCheckParity(s *Server, _ *http.Request, args map[string]interface{}) (string, error) {
	f, ok := args["item_id"].(float64)
	if !ok || f <= 0 {
		return "", fmt.Errorf("item_id is required")
	}
	item, err := s.db.GetMigrationItem(int64(f))
	if err != nil {
		return "", err
	}
	if item == nil {
		return "", fmt.Errorf("migration item %d not found", int64(f))
	}
	res, err := s.parityFor(item)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(res)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
