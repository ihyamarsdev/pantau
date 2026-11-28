package web

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"pantau/internal/store"
)

// hostEnvironmentRe is a slug, so "prod", "staging" or an operator's own "uat-2" all qualify, but nothing that needs escaping.
var hostEnvironmentRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// validHostLocation checks the location fields of a Host that is about to be saved. The Cloud Account link must name an
// account of the same provider, so a GCP Host can never reference an AWS credential set.
func (s *Server) validHostLocation(h *store.Host) error {
	if !slices.Contains(store.HostProviders, h.Provider) {
		return fmt.Errorf("invalid provider %q: must be one of %s", h.Provider, strings.Join(store.HostProviders, ", "))
	}
	if h.Environment != "" && !hostEnvironmentRe.MatchString(h.Environment) {
		return errors.New("invalid environment: use lowercase letters, digits and dashes (max 32 characters)")
	}
	if len(h.Region) > 64 {
		return errors.New("region must be at most 64 characters")
	}
	if len(h.InstanceID) > 256 {
		return errors.New("instance_id must be at most 256 characters")
	}
	if h.CloudAccountID < 0 {
		return errors.New("invalid cloud_account_id")
	}
	if h.CloudAccountID == 0 {
		return nil
	}
	acct, err := s.db.GetTFCloudAccount(h.CloudAccountID)
	if err != nil {
		return err
	}
	if acct == nil {
		return fmt.Errorf("cloud account %d not found", h.CloudAccountID)
	}
	if acct.Provider != h.Provider {
		return fmt.Errorf("cloud account %q is %s, but the host provider is %s", acct.Name, acct.Provider, h.Provider)
	}
	return nil
}
