package web

import (
	"encoding/json"
	"fmt"

	"pantau/internal/store"
)

// itemMissingReferences names every reference of the item that no longer exists in the database. A referenced record
// that was deleted leaves the id behind, so the check reads each one back.
func (s *Server) itemMissingReferences(item *store.MigrationItem) []string {
	missing := []string{}
	check := func(id int64, label string, exists func(int64) (bool, error)) {
		if id == 0 {
			return
		}
		ok, err := exists(id)
		if err != nil || !ok {
			missing = append(missing, fmt.Sprintf("%s %d no longer exists", label, id))
		}
	}
	hostExists := func(id int64) (bool, error) { h, err := s.db.GetHost(id); return h != nil, err }
	check(item.SourceHostID, "source host", hostExists)
	check(item.TargetHostID, "target host", hostExists)
	check(item.TerraformWorkspaceID, "terraform workspace", func(id int64) (bool, error) { ws, err := s.db.GetTFWorkspace(id); return ws != nil, err })
	check(item.AnsiblePlaybookID, "ansible playbook", func(id int64) (bool, error) { p, err := s.db.GetAnsiblePlaybook(id); return p != nil, err })
	return missing
}

// itemView is the item as the board reads it: the stored fields plus the computed reference and parity warnings.
func (s *Server) itemView(item *store.MigrationItem) map[string]interface{} {
	out := map[string]interface{}{}
	b, _ := json.Marshal(item)
	_ = json.Unmarshal(b, &out)
	missing := s.itemMissingReferences(item)
	out["missing_references"] = missing
	out["missing_reference"] = len(missing) > 0
	out["parity_stale"] = parityPassed(item.LastParityJSON) && !s.parityFresh(item)
	return out
}

// flagMissingCloudAccounts marks each host whose linked cloud account has been deleted. The link itself is kept, so the
// host is not silently detached; the flag tells the operator the credentials it expected are gone.
func (s *Server) flagMissingCloudAccounts(hosts []store.Host) {
	exists := map[int64]bool{}
	for i := range hosts {
		id := hosts[i].CloudAccountID
		if id == 0 {
			continue
		}
		ok, seen := exists[id]
		if !seen {
			acct, err := s.db.GetTFCloudAccount(id)
			ok = err == nil && acct != nil
			exists[id] = ok
		}
		hosts[i].MissingCloudAccount = !ok
	}
}
