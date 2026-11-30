package inventory

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/workqueue"
)

var classKind = schema.FromAPIVersionAndKind("storage.k8s.io/v1", "StorageClass")
var profileKind = schema.FromAPIVersionAndKind("cdi.kubevirt.io/v1beta1", "StorageProfile")

// Tracker shares the API client across a plan's sequential attempts.
type Tracker struct {
	client      dynamic.Interface
	collections []Collection
}

func NewTracker(config string) (*Tracker, error) {
	cfg, err := kube.Config(config)
	if err != nil {
		return nil, err
	}
	cfg.Burst = max(cfg.Burst, 2*len(WorkloadCollections()))
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Tracker{client: client, collections: WorkloadCollections()}, nil
}

type placement struct {
	claim types.NamespacedName
	node  string
}

type lookup struct {
	kind             schema.GroupVersionKind
	name             string
	parent           types.UID
	pv, node, driver string
}

type attemptTracker struct {
	*Tracker
	o           *Observer
	serial      sync.Mutex
	collections map[string]bool
	targets     map[lookup]types.UID
	facts       map[types.UID]Object
	placements  map[types.UID][]placement
	revision    uint64
	wake        chan struct{}
	queue       workqueue.TypedInterface[lookup]
	errors      map[lookup]string
}

func clusterKind(k schema.GroupVersionKind) bool {
	switch k {
	case namespaceKind, volumeKind, attachmentKind, classKind, profileKind, contentKind:
		return true
	}
	return false
}
func (t *Tracker) Begin(ctx context.Context, id string, names []string) (*ExecutionInventory, error) {
	if id == "" || len(names) == 0 {
		return nil, fmt.Errorf("tracker requires an execution ID and at least one workload namespace")
	}
	ctx, cancel := context.WithCancel(ctx)
	l := New(id)
	o := &Observer{ctx: ctx, cancel: cancel, ledgers: map[string]*Ledger{id: l}, unavailable: map[string]string{}, baselineGaps: map[schema.GroupVersionKind]string{}}
	o.first = &ExecutionInventory{o, l}
	a := &attemptTracker{Tracker: t, o: o, wake: make(chan struct{}, 1), targets: map[lookup]types.UID{}, collections: map[string]bool{}, facts: map[types.UID]Object{}, placements: map[types.UID][]placement{}, errors: map[lookup]string{}, queue: workqueue.NewTyped[lookup]()}
	o.tracker = a
	for _, ns := range names {
		if ns == "" {
			o.Close()
			return nil, fmt.Errorf("empty workload namespace")
		}
		key := lookup{kind: namespaceKind, name: ns}
		a.add(key)
		a.read(ctx, key, true)
		for _, c := range t.collections {
			if !clusterKind(c.Kind) {
				a.scope(ns, c, "")
			}
		}
	}
	if err := ctx.Err(); err != nil {
		o.Close()
		return nil, err
	}
	o.workers.Go(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		defer a.queue.ShutDown()
		for {
			select {
			case <-ctx.Done():
				return
			case <-a.wake:
				a.refresh(ctx, false)
			case <-ticker.C:
				a.refresh(ctx, false)
			}
		}
	})
	return o.first, nil
}
func (a *attemptTracker) resource(kind schema.GroupVersionKind) dynamic.NamespaceableResourceInterface {
	gvr, _ := meta.UnsafeGuessKindToResource(kind)
	return a.client.Resource(gvr)
}
func (a *attemptTracker) scope(ns string, c Collection, selector string) {
	k := ns + "/" + c.Resource
	if a.collections[k] {
		return
	}
	a.collections[k] = true
	collection := collection{client: a.resource(c.Kind).Namespace(ns), Collection: c, selector: selector, scopeName: ns}
	a.o.collections = append(a.o.collections, collection)
	ready := make(chan struct{})
	a.o.workers.Go(func() { a.o.follow(a.o.ctx, collection, func() { close(ready) }) })
	<-ready
}
func (e *ExecutionInventory) TrackSnapshotNamespace(ns string) error {
	a := e.observer.tracker
	a.serial.Lock()
	defer a.serial.Unlock()
	if ns == "" {
		return fmt.Errorf("empty snapshot namespace")
	}
	a.scope(ns, Collection{snapshotKind, "volumesnapshots"}, ExecutionLabel+"="+e.ledger.executionID)
	return a.o.ctx.Err()
}
func (e *ExecutionInventory) TrackStorageClass(name string) {
	a := e.observer.tracker
	a.serial.Lock()
	defer a.serial.Unlock()
	a.add(lookup{kind: classKind, name: name})
}
func (e *ExecutionInventory) Close() { e.observer.Close() }

func (a *attemptTracker) add(k lookup) {
	if k.name == "" {
		return
	}
	if _, exists := a.targets[k]; !exists {
		a.targets[k] = ""
		a.queue.Add(k)
	}
}

// observe remembers storage bindings and scheduled volumes across parent deletion.
func (a *attemptTracker) observe(obj Object) {
	a.revision++
	changed := false
	switch obj.GroupVersionKind() {
	case claimKind, snapshotKind:
		if obj.boundVolume != "" && a.facts[obj.UID].boundVolume != obj.boundVolume {
			changed = true
			a.facts[obj.UID] = obj
		}
	case podKind:
		if obj.node != "" {
			for _, r := range obj.relationships {
				if r.consumption {
					p := placement{types.NamespacedName{Namespace: r.target.Namespace, Name: r.target.Name}, obj.node}
					if !slices.Contains(a.placements[obj.UID], p) {
						changed = true
						a.placements[obj.UID] = append(a.placements[obj.UID], p)
					}
				}
			}
		}
	}
	if changed {
		select {
		case a.wake <- struct{}{}:
		default:
		}
	}
}

type relatedObjects struct {
	claims  map[types.NamespacedName][]Record
	tracker *attemptTracker
}
type spreadRule interface {
	Spread(Record, relatedObjects) []lookup
}
type boundRule struct{ kind schema.GroupVersionKind }

func (rule boundRule) Spread(r Record, k relatedObjects) []lookup {
	return []lookup{{kind: rule.kind, name: k.tracker.facts[r.UID].boundVolume, parent: r.UID}}
}

type profileRule struct{}

func (profileRule) Spread(r Record, _ relatedObjects) []lookup {
	return []lookup{{kind: profileKind, name: r.Name, parent: r.UID}}
}

type podRule struct{}

func (podRule) Spread(r Record, k relatedObjects) []lookup {
	a := k.tracker
	var lookups []lookup
	for _, p := range a.placements[r.UID] {
		matches := k.claims[p.claim]
		if len(matches) != 1 {
			continue
		}
		claim := matches[0]
		pvkey := lookup{kind: volumeKind, name: a.facts[claim.UID].boundVolume, parent: claim.UID}
		pv := a.o.first.ledger.objects[a.targets[pvkey]]
		if pv.handle == "" || pv.driver == "" {
			continue
		}
		name := fmt.Sprintf("csi-%x", sha256.Sum256([]byte(pv.handle+pv.driver+p.node)))
		lookups = append(lookups, lookup{kind: attachmentKind, name: name, pv: pv.Name, parent: pv.UID, node: p.node, driver: pv.driver})
	}
	return lookups
}

var spreadRules = map[schema.GroupVersionKind]spreadRule{claimKind: boundRule{volumeKind}, snapshotKind: boundRule{contentKind}, classKind: profileRule{}, podKind: podRule{}}

func (a *attemptTracker) spread() uint64 {
	a.o.mu.Lock()
	defer a.o.mu.Unlock()
	history := a.o.first.ledger.Snapshot().History
	k := relatedObjects{tracker: a, claims: map[types.NamespacedName][]Record{}}
	for _, r := range history {
		if r.GroupVersionKind() == claimKind {
			key := types.NamespacedName{Namespace: r.Namespace, Name: r.Name}
			k.claims[key] = append(k.claims[key], r)
		}
	}
	for _, r := range history {
		if rule := spreadRules[r.GroupVersionKind()]; rule != nil {
			for _, lookup := range rule.Spread(r, k) {
				a.add(lookup)
			}
		}
	}
	return a.revision
}
func (a *attemptTracker) matches(k lookup, obj Object) bool {
	if k.parent == "" {
		return obj.ExecutionID == a.o.first.ledger.executionID
	}
	if k.kind == attachmentKind {
		if obj.driver != k.driver || obj.node != k.node {
			return false
		}
		for _, r := range obj.relationships {
			if r.target.Name == k.pv {
				return true
			}
		}
		return false
	}
	if k.kind == profileKind {
		for _, r := range obj.OwnerReferences {
			if r.UID == k.parent && r.Kind == classKind.Kind && r.Name == k.name {
				return true
			}
		}
		return false
	}
	for _, r := range obj.relationships {
		p := a.o.first.ledger.objects[k.parent]
		if r.target.UID == k.parent && r.target.Name == p.Name && r.target.Namespace == p.Namespace {
			return true
		}
	}
	return false
}
func (a *attemptTracker) read(ctx context.Context, k lookup, baseline bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := a.resource(k.kind).Get(ctx, k.name, metav1.GetOptions{})
	var obj Object
	missing := apierrors.IsNotFound(err)
	if status, ok := err.(apierrors.APIStatus); missing && ok {
		details := status.Status().Details
		missing = details != nil && details.Name == k.name
	}
	if err == nil {
		obj, err = FromObject(k.kind, raw)
	}
	if err != nil && !missing {
		a.errors[k] = fmt.Sprintf("%s %s: %v", k.kind.Kind, k.name, err)
		return
	}
	delete(a.errors, k)
	o := a.o
	o.mu.Lock()
	defer o.mu.Unlock()
	old := a.targets[k]
	l := o.first.ledger
	if old != "" && (missing || old != obj.UID) {
		if entry := l.objects[old]; !entry.Deleted {
			if err := o.record(watch.Deleted, entry.Object, false); err != nil {
				a.errors[k] = err.Error()
				return
			}
		}
	}
	if missing {
		if k.kind == namespaceKind && old == "" {
			for _, entry := range l.objects {
				if entry.Namespace == k.name && !entry.presentBeforeExecution && entry.ExecutionID != l.executionID {
					a.errors[k] = fmt.Sprintf("namespace %s disappeared before its execution label could be verified", k.name)
					break
				}
			}
		}
		return
	}
	if !baseline && old != obj.UID && !a.matches(k, obj) {
		return
	}
	if entry, ok := l.objects[obj.UID]; ok && entry.ResourceVersion == obj.ResourceVersion && old == obj.UID {
		return
	}
	if err := o.record(watch.Modified, obj, baseline); err != nil {
		a.errors[k] = err.Error()
		return
	}
	a.targets[k] = obj.UID
}
func (a *attemptTracker) refresh(ctx context.Context, confirm bool) Snapshot {
	a.serial.Lock()
	defer a.serial.Unlock()
	if confirm {
		for _, c := range a.o.collections {
			a.o.mu.Lock()
			rev := a.revision
			a.o.mu.Unlock()
			items, _, err := c.list(ctx)
			if err != nil {
				a.errors[lookup{kind: c.Kind, name: c.scopeName}] = c.description() + ": " + err.Error()
				continue
			}
			delete(a.errors, lookup{kind: c.Kind, name: c.scopeName})
			a.o.mu.Lock()
			for uid, obj := range items {
				if entry, seen := a.o.first.ledger.objects[uid]; !seen || (rev == a.revision && !entry.Deleted && entry.ResourceVersion != obj.ResourceVersion) {
					_ = a.o.record(watch.Modified, obj, false)
				}
			}
			a.o.mu.Unlock()
		}
	}
	for k := range a.targets {
		a.queue.Add(k)
	}
	for {
		rev := a.spread()
		if a.queue.Len() == 0 || ctx.Err() != nil {
			a.o.mu.Lock()
			if rev == a.revision || ctx.Err() != nil {
				break
			}
			a.o.mu.Unlock()
			continue
		}
		for n := a.queue.Len(); n > 0 && ctx.Err() == nil; n-- {
			key, _ := a.queue.Get()
			a.read(ctx, key, false)
			a.queue.Done(key)
		}
	}
	s := a.o.first.snapshotLocked()
	a.o.mu.Unlock()
	s.Gaps = append(s.Gaps, slices.Collect(maps.Values(a.errors))...)
	slices.Sort(s.Gaps)
	return s
}
