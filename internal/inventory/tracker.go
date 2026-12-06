package inventory

import (
	"context"

	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

type attemptTracker struct {
	*Tracker
	o               *Observer
	serial          sync.Mutex
	collections     map[string]bool
	executionLabels []string
	targets         map[trackedLookup]types.UID
	wake            chan struct{}
	queue           workqueue.TypedInterface[trackedLookup]
	errors          map[trackedLookup]string
}

func (t *Tracker) collection(kind schema.GroupVersionKind) (Collection, bool) {
	for _, c := range t.collections {
		if c.Kind == kind {
			return c, true
		}
	}
	return Collection{}, false
}
func (a *attemptTracker) resource(kind schema.GroupVersionKind) (dynamic.NamespaceableResourceInterface, error) {
	c, ok := a.collection(kind)
	if !ok {
		return nil, fmt.Errorf("no collection declared for %s", kind)
	}
	return a.client.Resource(kind.GroupVersion().WithResource(c.Resource)), nil
}
func (a *attemptTracker) scope(ns string, c Collection, selector string) {
	k := ns + "/" + c.Resource
	if a.collections[k] {
		return
	}
	a.collections[k] = true
	collection := collection{client: a.client.Resource(c.Kind.GroupVersion().WithResource(c.Resource)).Namespace(ns), Collection: c, selector: selector, scopeName: ns, executionLabels: a.executionLabels}
	a.o.collections = append(a.o.collections, collection)
	ready := make(chan struct{})
	a.o.workers.Go(func() { a.o.follow(a.o.ctx, collection, func() { close(ready) }) })
	<-ready
}
func (a *attemptTracker) add(k trackedLookup) {
	if k.name == "" {
		return
	}
	if _, exists := a.targets[k]; !exists {
		a.targets[k] = ""
		a.queue.Add(k)
		select {
		case a.wake <- struct{}{}:
		default:
		}
	}
}

func (a *attemptTracker) read(ctx context.Context, k trackedLookup, baseline bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resource, err := a.resource(k.kind)
	if err != nil {
		a.errors[k] = err.Error()
		return
	}
	raw, err := resource.Get(ctx, k.name, metav1.GetOptions{})
	var obj Object
	missing := apierrors.IsNotFound(err)
	if status, ok := err.(apierrors.APIStatus); missing && ok {
		details := status.Status().Details
		missing = details != nil && details.Name == k.name
	}
	if err == nil {
		obj, err = observeObject(k.kind, raw, a.executionLabels...)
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
	if missing || (old != "" && old != obj.UID) {
		ref := corev1.ObjectReference{Name: k.name, UID: old}
		ref.SetGroupVersionKind(k.kind)
		if err := o.resolver.missing(ref, time.Now()); err != nil {
			a.errors[k] = err.Error()
			return
		}
		if o.changed != nil {
			close(o.changed)
			o.changed = nil
		}
	}
	if missing {
		return
	}
	obj, accepted, err := o.resolver.acceptLookup(k, obj, baseline, old)
	if err != nil {
		a.errors[k] = err.Error()
		return
	}
	if !accepted {
		return
	}
	if err := o.record(watch.Modified, obj, baseline); err != nil {
		a.errors[k] = err.Error()
		return
	}
	a.targets[k] = obj.UID
}
func (a *attemptTracker) refresh(ctx context.Context) {
	a.serial.Lock()
	defer a.serial.Unlock()
	a.o.mu.Lock()
	for k := range a.targets {
		a.queue.Add(k)
	}
	a.o.mu.Unlock()
	for a.queue.Len() > 0 && ctx.Err() == nil {
		key, _ := a.queue.Get()
		a.read(ctx, key, false)
		a.queue.Done(key)
	}
	a.o.mu.Lock()
	a.o.resolver.setLookupGaps(slices.Collect(maps.Values(a.errors)))
	a.o.mu.Unlock()
}
