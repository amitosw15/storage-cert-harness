// Package inventory attributes Kubernetes observations to one execution on one cluster.
package inventory

import (
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

type Record struct {
	Observation
	FirstSeen, LastSeen    time.Time
	Deleted                bool
	PresentBeforeExecution bool
	NamespaceUID           types.UID
	Evidence               string
	Consumes               []corev1.ObjectReference
}

// GetByUID returns a detached copy of a recorded object.
func (l *Ledger) GetByUID(uid types.UID) (Record, bool) {
	e, ok := l.objects[uid]
	if !ok {
		return Record{}, false
	}
	r := e.Record
	r.PresentBeforeExecution = e.presentBeforeExecution
	r.PartialObjectMetadata = *r.DeepCopy()
	if r.data != nil {
		r.data = r.data.DeepCopyObject()
	}
	r.Relationships = slices.Clone(r.Relationships)
	r.Consumes = slices.Clone(r.Consumes)
	return r, true
}

// FindByName returns all recorded identities for a resource name.
func (l *Ledger) FindByName(kind schema.GroupVersionKind, namespace, name string) []Record {
	ids := l.byName[objectKey(kind, namespace, name)]
	records := make([]Record, 0, len(ids))
	for _, uid := range ids {
		if r, ok := l.GetByUID(uid); ok {
			records = append(records, r)
		}
	}
	return records
}

// List returns detached copies of all records.
func (l *Ledger) List() []Record {
	records := make([]Record, 0, len(l.objects))
	for uid := range l.objects {
		r, _ := l.GetByUID(uid)
		records = append(records, r)
	}
	return records
}

type entry struct {
	Record
	presentBeforeExecution bool
}

// Ledger has a single writer. Read snapshots on the same observation loop.
type Ledger struct {
	executionID string
	objects     map[types.UID]entry
	byName      map[key][]types.UID
	gaps        map[schema.GroupVersionKind]string
	lookupGaps  []string
}

func New(executionID string) *Ledger {
	return &Ledger{executionID: executionID, objects: make(map[types.UID]entry), byName: make(map[key][]types.UID), gaps: make(map[schema.GroupVersionKind]string)}
}

// ExecutionID identifies the execution associated with this ledger.
func (l *Ledger) ExecutionID() string {
	return l.executionID
}

// CoverageGaps returns recorded collection and lookup errors.
func (l *Ledger) CoverageGaps() (map[schema.GroupVersionKind]string, []string) {
	gaps := make(map[schema.GroupVersionKind]string, len(l.gaps))
	for kind, reason := range l.gaps {
		gaps[kind] = reason
	}
	return gaps, slices.Clone(l.lookupGaps)
}

// RecordGap stores a coverage gap and the attribution evidence supplied by the resolver.
func (l *Ledger) RecordGap(resource schema.GroupVersionKind, reason string, attributed []Record) {
	if _, exists := l.gaps[resource]; exists {
		return
	}
	for _, record := range attributed {
		e, exists := l.objects[record.UID]
		if !exists {
			continue
		}
		e.NamespaceUID = record.NamespaceUID
		e.Evidence = record.Evidence
		l.objects[record.UID] = e
	}
	l.gaps[resource] = reason
}

// Seed records a UID from the pre-execution list so it stays excluded from this execution’s inventory.
func (l *Ledger) Seed(o Observation, at time.Time) error {
	return l.record(watch.Added, o, at, true)
}

// Observe consumes one collection's watch events in stream order.
func (l *Ledger) Observe(event watch.EventType, o Observation, at time.Time) error {
	switch event {
	case watch.Added, watch.Modified, watch.Deleted:
	default:
		return fmt.Errorf("unknown inventory event %q", event)
	}
	return l.record(event, o, at, false)
}

func (l *Ledger) ObserveMissing(ref corev1.ObjectReference, at time.Time) error {
	entry, ok := l.objects[ref.UID]
	if !ok || entry.Deleted {
		return nil
	}
	return l.Observe(watch.Deleted, entry.Observation, at)
}

func (l *Ledger) SetLookupGaps(gaps []string) {
	l.lookupGaps = slices.Clone(gaps)
}

func (l *Ledger) record(event watch.EventType, o Observation, at time.Time, presentBeforeExecution bool) error {
	if o.UID == "" || o.Name == "" {
		return fmt.Errorf("object has no identity")
	}
	e, exists := l.objects[o.UID]
	if !exists {
		e.FirstSeen = at
		k := objectKey(o.GroupVersionKind(), o.Namespace, o.Name)
		l.byName[k] = append(l.byName[k], o.UID)
	}
	if exists && (e.GroupVersionKind() != o.GroupVersionKind() || e.Name != o.Name || e.Namespace != o.Namespace) {
		return fmt.Errorf("identity changed for UID %s", o.UID)
	}
	if e.Deleted && event != watch.Deleted {
		return nil
	}
	o.PartialObjectMetadata = *o.DeepCopy()
	if o.data != nil {
		o.data = o.data.DeepCopyObject()
	}
	o.Relationships = slices.Clone(o.Relationships)
	if exists {
		if o.boundVolume == "" {
			o.boundVolume = e.boundVolume
		}
		if o.ExecutionID == "" {
			o.ExecutionID = e.ExecutionID
		}
		if len(o.Relationships) == 0 {
			o.Relationships = e.Relationships
		} else {
			for _, link := range e.Relationships {
				// An observed target UID remains evidence after a rebind.
				if link.Consumption || (link.Match == MatchByUID && link.Target.UID != "") {
					o.addRelationship(link)
				}
			}
		}
		for _, owner := range e.OwnerReferences {
			if !slices.ContainsFunc(o.OwnerReferences, func(ref metav1.OwnerReference) bool { return ref.UID == owner.UID }) {
				o.OwnerReferences = append(o.OwnerReferences, owner)
			}
		}
	}
	e.Observation = o
	e.LastSeen = at
	e.Deleted = event == watch.Deleted
	e.presentBeforeExecution = e.presentBeforeExecution || presentBeforeExecution
	l.objects[o.UID] = e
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

type key struct {
	schema.GroupKind
	types.NamespacedName
}

func objectKey(kind schema.GroupVersionKind, namespace, name string) key {
	return key{kind.GroupKind(), types.NamespacedName{Namespace: namespace, Name: name}}
}
