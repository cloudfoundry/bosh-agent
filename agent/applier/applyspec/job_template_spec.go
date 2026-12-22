package applyspec

import (
	models "github.com/cloudfoundry/bosh-agent/v2/agent/applier/models"
)

type JobTemplateSpec struct {
	Name          string   `json:"name"`
	Version       string   `json:"version"`
	Supervisor    string   `json:"supervisor,omitempty"`
	SchemaVersion string   `json:"schema_version,omitempty"`
	StartsAfter   []string `json:"starts_after,omitempty"`
}

func (s *JobTemplateSpec) AsJob() models.Job {
	return models.Job{
		Name:          s.Name,
		Version:       s.Version,
		Supervisor:    s.Supervisor,
		SchemaVersion: s.SchemaVersion,
		StartsAfter:   s.StartsAfter,
	}
}
