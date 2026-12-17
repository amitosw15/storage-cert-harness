package inventory

import (
	"maps"
	"slices"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type MatchMode uint8

const (
	MatchByUID MatchMode = iota
	MatchByUniqueName
)

type Relationship struct {
	Kind        string
	Target      core.Resource
	Match       MatchMode
	Consumption bool
}
type OwnerReference struct{ APIVersion, Kind, Name, UID string }
type ResourceMetadata struct {
	core.Resource
	ResourceVersion   string
	DeletionTimestamp *time.Time
	Finalizers        []string
	Labels            map[string]string
	OwnerReferences   []OwnerReference
}

func (m ResourceMetadata) clone() ResourceMetadata {
	m.Finalizers = slices.Clone(m.Finalizers)
	m.Labels = maps.Clone(m.Labels)
	m.OwnerReferences = slices.Clone(m.OwnerReferences)
	if m.DeletionTimestamp != nil {
		v := *m.DeletionTimestamp
		m.DeletionTimestamp = &v
	}
	return m
}

type Observation struct {
	payload SourcePayload
	ResourceMetadata
	ExecutionID       string
	SkipCleanupWait   bool
	CleanupWaitReason string
	Relationships     []Relationship
}

// LedgerObject provides one observation containing the resource identity and tracking data.
type LedgerObject interface {
	LedgerData() Observation
}

// SourcePayload holds only fields explicitly retained by the source translator.
type SourcePayload interface {
	Clone() SourcePayload
}

func (o Observation) Resource() core.Resource { return o.ResourceMetadata.Resource }
func (o Observation) LedgerData() Observation { return o }

// WithSourceData attaches the source translator's sanitized fields.
func (o Observation) WithSourceData(data SourcePayload) Observation {
	o.payload = data
	return o
}
