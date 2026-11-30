// Package inventory attributes Kubernetes observations to one execution on one cluster.
package inventory

import (
	"cmp"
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
	Object
	FirstSeen, LastSeen time.Time
	Deleted             bool
	NamespaceUID        types.UID
	Evidence            string
	Consumes            []corev1.ObjectReference
}

type entry struct {
	Record
	presentBeforeExecution bool
}

// Ledger has a single writer. Read snapshots on the same observation loop.
type Ledger struct {
	executionID string
	objects     map[types.UID]entry
	gaps        map[schema.GroupVersionKind]string
}

func New(executionID string) *Ledger {
	return &Ledger{executionID: executionID, objects: make(map[types.UID]entry), gaps: make(map[schema.GroupVersionKind]string)}
}

// MarkGap records permanent loss of observation history for one collection.
func (l *Ledger) MarkGap(resource schema.GroupVersionKind, reason string) {
	if _, exists := l.gaps[resource]; exists {
		return
	}
	// Preserve proven attribution before disabling name-only links across the gap.
	for _, record := range l.Snapshot().History {
		e := l.objects[record.UID]
		e.NamespaceUID = record.NamespaceUID
		e.Evidence = record.Evidence
		l.objects[record.UID] = e
	}
	l.gaps[resource] = reason
}

// Seed records a UID from the pre-execution list so it stays excluded from this execution’s inventory.
func (l *Ledger) Seed(o Object, at time.Time) error { return l.record(watch.Added, o, at, true) }

// Observe consumes one collection's watch events in stream order.
func (l *Ledger) Observe(event watch.EventType, o Object, at time.Time) error {
	switch event {
	case watch.Added, watch.Modified, watch.Deleted:
	default:
		return fmt.Errorf("unknown inventory event %q", event)
	}
	return l.record(event, o, at, false)
}

func (l *Ledger) record(event watch.EventType, o Object, at time.Time, presentBeforeExecution bool) error {
	if o.UID == "" || o.Name == "" {
		return fmt.Errorf("object has no identity")
	}
	e, exists := l.objects[o.UID]
	if !exists {
		e.FirstSeen = at
	}
	if exists && (e.GroupVersionKind() != o.GroupVersionKind() || e.Name != o.Name || e.Namespace != o.Namespace) {
		return fmt.Errorf("identity changed for UID %s", o.UID)
	}
	if e.Deleted && event != watch.Deleted {
		return nil
	}
	if exists {
		if o.ExecutionID == "" {
			o.ExecutionID = e.ExecutionID
		}
		if len(o.relationships) == 0 {
			o.relationships = e.relationships
		} else {
			for _, link := range e.relationships {
				// An observed target UID remains evidence after a rebind.
				if link.consumption || (link.match == matchByUID && link.target.UID != "") {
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
	e.Object = o
	e.LastSeen = at
	e.Deleted = event == watch.Deleted
	e.presentBeforeExecution = e.presentBeforeExecution || presentBeforeExecution
	l.objects[o.UID] = e
	return nil
}

type Snapshot struct {
	History   []Record
	Survivors []Record
	Gaps      []string
}

type key struct {
	schema.GroupKind
	types.NamespacedName
}

func objectKey(kind schema.GroupVersionKind, namespace, name string) key {
	return key{kind.GroupKind(), types.NamespacedName{Namespace: namespace, Name: name}}
}

type edge struct {
	child        types.UID
	reason       string
	namespaceUID types.UID
}

func (l *Ledger) matchesOwner(ref metav1.OwnerReference, childNamespace string) bool {
	parent, ok := l.objects[ref.UID]
	if !ok || parent.Name != ref.Name || (parent.Namespace != "" && parent.Namespace != childNamespace) {
		return false
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Version != "" && gv.WithKind(ref.Kind).GroupKind() == parent.GroupVersionKind().GroupKind()
}

// Snapshot includes deleted parents in attribution. Callers must treat returned records as read-only.
func (l *Ledger) Snapshot() Snapshot {
	var s Snapshot
	index := map[key][]types.UID{}
	incomplete := map[schema.GroupKind]bool{}
	for resource, reason := range l.gaps {
		s.Gaps = append(s.Gaps, fmt.Sprintf("%s: %s", resource, reason))
		incomplete[resource.GroupKind()] = true
	}
	for uid, e := range l.objects {
		k := objectKey(e.GroupVersionKind(), e.Namespace, e.Name)
		index[k] = append(index[k], uid)
	}
	children := map[types.UID][]edge{}
	ambiguous := map[types.UID][]types.UID{}
	owned := map[types.UID]Record{}
	var queue []types.UID
	for uid, e := range l.objects {
		if e.presentBeforeExecution {
			continue
		}
		if e.Evidence != "" {
			owned[uid] = e.Record
			queue = append(queue, uid)
			continue
		}
		for _, owner := range e.OwnerReferences {
			if l.matchesOwner(owner, e.Namespace) {
				children[owner.UID] = append(children[owner.UID], edge{child: uid, reason: "owner " + string(owner.UID)})
			}
		}
		if l.executionID != "" && e.ExecutionID == l.executionID {
			r := e.Record
			r.Evidence = "execution label"
			owned[uid] = r
			queue = append(queue, uid)
		}
		if e.Namespace != "" {
			namespace := namespaceKind
			ids := index[objectKey(namespace, "", e.Namespace)]
			if len(ids) == 1 && !incomplete[namespace.GroupKind()] {
				children[ids[0]] = append(children[ids[0]], edge{uid, "namespace " + string(ids[0]), ids[0]})
			} else {
				ambiguous[uid] = ids
			}
			continue
		}
		for _, link := range e.relationships {
			if link.consumption {
				continue
			}
			b := link.target
			ids := index[objectKey(b.GroupVersionKind(), b.Namespace, b.Name)]
			parent := b.UID
			if link.match == matchByUniqueName {
				if len(ids) != 1 || incomplete[b.GroupVersionKind().GroupKind()] {
					ambiguous[uid] = append(ambiguous[uid], ids...)
					continue
				}
				parent = ids[0]
			}
			if slices.Contains(ids, parent) {
				children[parent] = append(children[parent], edge{child: uid, reason: "binding " + string(parent)})
			}
		}
	}
	slices.Sort(queue)
	for i := 0; i < len(queue); i++ {
		for _, link := range children[queue[i]] {
			if _, seen := owned[link.child]; seen {
				continue
			}
			r := l.objects[link.child].Record
			r.Evidence = link.reason
			r.NamespaceUID = link.namespaceUID
			if r.Namespace != "" && r.Namespace == owned[queue[i]].Namespace {
				r.NamespaceUID = owned[queue[i]].NamespaceUID
			}
			owned[r.UID] = r
			queue = append(queue, r.UID)
		}
	}
	for uid, ids := range ambiguous {
		if _, ok := owned[uid]; ok {
			continue
		}
		for _, id := range ids {
			if _, ok := owned[id]; ok {
				e := l.objects[uid]
				s.Gaps = append(s.Gaps, fmt.Sprintf("%s %s (%s): ambiguous identity", e.Kind, e.Name, uid))
				break
			}
		}
	}
	for _, r := range owned {
		for _, link := range r.relationships {
			if !link.consumption {
				continue
			}
			ref := link.target
			ids := index[objectKey(ref.GroupVersionKind(), ref.Namespace, ref.Name)]
			if len(ids) == 1 && !incomplete[ref.GroupVersionKind().GroupKind()] {
				ref.UID = ids[0]
			}
			r.Consumes = append(r.Consumes, ref)
		}
		s.History = append(s.History, r)
	}
	slices.SortFunc(s.History, func(a, b Record) int { return cmp.Compare(a.UID, b.UID) })
	for _, r := range s.History {
		if !r.Deleted {
			s.Survivors = append(s.Survivors, r)
		}
	}
	slices.Sort(s.Gaps)
	return s
}
