// Package inventory records resource observations for an execution.
package inventory

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type ResourceEventType string

const (
	ResourceAdded   ResourceEventType = "ADDED"
	ResourceUpdated ResourceEventType = "MODIFIED"
	ResourceDeleted ResourceEventType = "DELETED"
)

// ResourceReader returns detached records, including deleted resources.
type ResourceReader interface {
	GetByID(source, uid string) (Record, bool)
	FindByName(kind ResourceKind, namespace, name string) []Record
}

type Record struct {
	Observation
	FirstSeen, LastSeen    time.Time
	Deleted                bool
	PresentBeforeExecution bool
	NamespaceUID           string
	Evidence               string
	Consumes               []core.Resource
}

// SourceData copies the sanitized fields only when discovery needs them.
func (r Record) SourceData() SourcePayload {
	if r.payload == nil {
		return nil
	}
	return r.payload.Clone()
}

// Resource returns the shared resource representation of this record.
func (r Record) Resource() core.Resource {
	resource := r.ResourceMetadata.Resource
	resource.LastSeen = r.LastSeen.UTC().Format(time.RFC3339)
	return resource
}

// GetByID returns a record using its source and identifier.
func (l *Ledger) GetByID(source, uid string) (Record, bool) {
	r, ok := l.objects[resourceID{source, uid}]
	if !ok {
		return Record{}, false
	}
	r.ResourceMetadata = r.clone()
	r.Relationships = slices.Clone(r.Relationships)
	r.Consumes = slices.Clone(r.Consumes)
	return r, true
}

// FindByName returns all recorded identities for a resource name.
func (l *Ledger) FindByName(kind ResourceKind, namespace, name string) []Record {
	ids := l.byName[ledgerObjectKey(kind, namespace, name)]
	records := make([]Record, 0, len(ids))
	for _, uid := range ids {
		if r, ok := l.GetByID(uid.source, uid.uid); ok {
			records = append(records, r)
		}
	}
	return records
}

// List returns detached copies of all records.
func (l *Ledger) List() []Record {
	records := make([]Record, 0, len(l.objects))
	for id := range l.objects {
		r, _ := l.GetByID(id.source, id.uid)
		records = append(records, r)
	}
	return records
}

// Ledger has a single writer. Read snapshots on the same observation loop.
type Ledger struct {
	executionID string
	objects     map[resourceID]Record
	byName      map[ledgerKey][]resourceID
	gaps        map[ResourceKind]string
	lookupGaps  []string
}

func New(executionID string) *Ledger {
	return &Ledger{executionID: executionID, objects: make(map[resourceID]Record), byName: make(map[ledgerKey][]resourceID), gaps: make(map[ResourceKind]string)}
}

// ExecutionID identifies the execution associated with this ledger.
func (l *Ledger) ExecutionID() string {
	return l.executionID
}

// CoverageGaps returns recorded collection and lookup errors.
func (l *Ledger) CoverageGaps() (map[ResourceKind]string, []string) {
	gaps := make(map[ResourceKind]string, len(l.gaps))
	for kind, reason := range l.gaps {
		gaps[kind] = reason
	}
	return gaps, slices.Clone(l.lookupGaps)
}

// RecordGap stores a coverage gap and the attribution evidence supplied by the resolver.
func (l *Ledger) RecordGap(resource ResourceKind, reason string, attributed []Record) {
	if _, exists := l.gaps[resource]; exists {
		return
	}
	for _, record := range attributed {
		e, exists := l.objects[resourceID{record.Source, record.UID}]
		if !exists {
			continue
		}
		e.NamespaceUID = record.NamespaceUID
		e.Evidence = record.Evidence
		l.objects[resourceID{record.Source, record.UID}] = e
	}
	l.gaps[resource] = reason
}

// Seed records a UID from the pre-execution list so it stays excluded from this execution’s inventory.
func (l *Ledger) Seed(object LedgerObject, at time.Time) error {
	return l.record(ResourceAdded, object, at, true)
}

// Observe consumes one collection's watch events in stream order.
func (l *Ledger) Observe(event ResourceEventType, object LedgerObject, at time.Time) error {
	switch event {
	case ResourceAdded, ResourceUpdated, ResourceDeleted:
	default:
		return fmt.Errorf("unknown inventory event %q", event)
	}
	return l.record(event, object, at, false)
}

// ObserveMissingResource marks one source's resource as deleted.
func (l *Ledger) ObserveMissingResource(source, uid string, at time.Time) error {
	record, ok := l.GetByID(source, uid)
	if !ok || record.Deleted {
		return nil
	}
	return l.Observe(ResourceDeleted, record.Observation, at)
}

func (l *Ledger) SetLookupGaps(gaps []string) {
	l.lookupGaps = slices.Clone(gaps)
}

func (l *Ledger) record(event ResourceEventType, object LedgerObject, at time.Time, presentBeforeExecution bool) error {
	if object == nil {
		return fmt.Errorf("missing resource")
	}
	o := object.LedgerData()

	if o.UID == "" || o.Name == "" {
		return fmt.Errorf("object has no identity")
	}
	id := resourceID{o.Source, o.UID}
	e, exists := l.objects[id]
	if !exists {
		e.FirstSeen = at
		k := ledgerObjectKey(ResourceKind{Source: o.Source, APIVersion: o.APIVersion, Kind: o.Kind}, o.Namespace, o.Name)
		l.byName[k] = append(l.byName[k], id)
	}
	if exists && ((e.Source != o.Source || e.APIVersion != o.APIVersion || e.Kind != o.Kind) || e.Name != o.Name || e.Namespace != o.Namespace) {
		return fmt.Errorf("identity changed for UID %s", o.UID)
	}
	if e.Deleted && event != ResourceDeleted {
		return nil
	}
	o.ResourceMetadata = o.clone()
	o.Relationships = slices.Clone(o.Relationships)
	if o.payload != nil {
		o.payload = o.payload.Clone()
	} else {
		o.payload = e.payload
	}
	e.Observation = o
	e.LastSeen = at
	e.Deleted = event == ResourceDeleted
	e.PresentBeforeExecution = e.PresentBeforeExecution || presentBeforeExecution
	l.objects[id] = e
	return nil
}

type Inventory struct {
	History   []Record
	Survivors []Record
	Gaps      []string
}

type CompletionStatus struct {
	Done      bool
	Inventory Inventory
}

type resourceID struct{ source, uid string }

type ResourceKind struct{ Source, APIVersion, Kind string }
type ledgerKey struct{ source, group, kind, namespace, name string }

func ledgerObjectKey(kind ResourceKind, namespace, name string) ledgerKey {
	group, _, hasGroup := strings.Cut(kind.APIVersion, "/")
	if !hasGroup {
		group = ""
	}
	return ledgerKey{kind.Source, group, kind.Kind, namespace, name}
}
