// Package provision builds offline previews. It never connects to a database.
package provision

import (
	"errors"
	"regexp"
)

var slugPattern = regexp.MustCompile("^[a-z][a-z0-9_]{0,31}$")

// Plan describes isolated resources, not executable SQL or a deployment.
type Plan struct {
	Project         string   `json:"project"`
	Database        string   `json:"database"`
	OwnerRole       string   `json:"owner_role"`
	MigrationRole   string   `json:"migration_role"`
	ApplicationRole string   `json:"application_role"`
	ReaderRole      string   `json:"reader_role"`
	Mode            string   `json:"mode"`
	Steps           []string `json:"steps"`
}

func Preview(project string) (Plan, error) {
	if !slugPattern.MatchString(project) {
		return Plan{}, errors.New("project must start with a lowercase ASCII letter and contain at most 32 lowercase letters, digits or underscores")
	}
	return Plan{
		Project: project, Database: "gc_" + project,
		OwnerRole:       "gc_" + project + "_owner",
		MigrationRole:   "gc_" + project + "_migrate",
		ApplicationRole: "gc_" + project + "_app",
		ReaderRole:      "gc_" + project + "_reader",
		Mode:            "offline-preview",
		Steps: []string{
			"Verify project identity, authorization and reserved-name collisions",
			"Reserve isolated database and distinct roles; deny public access",
			"Assign least-privilege grants; configure scoped migration and application identities",
			"Verify role separation and cross-project denial using synthetic data",
			"Verify independent backup and restore before onboarding data",
		},
	}, nil
}
