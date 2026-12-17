package inventory

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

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
	return NewTrackerForConfig(cfg)
}

func NewTrackerForConfig(config *rest.Config) (*Tracker, error) {
	cfg := rest.CopyConfig(config)
	cfg.Burst = max(cfg.Burst, 2*len(WorkloadCollections()))
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Tracker{client: client, collections: WorkloadCollections()}, nil
}

type attemptTracker struct {
	*Tracker
	o               *watchGroup
	serial          sync.Mutex
	targetMu        sync.Mutex
	collections     map[string]bool
	executionLabels []string
	targets         map[TrackedLookup]types.UID
	wake            chan struct{}
	errors          map[TrackedLookup]string
}

// Session tracks the collections and named lookups for one execution.
type Session struct {
	tracker *attemptTracker
	startMu sync.Mutex
	started bool
}

// NewSession creates a session before callbacks can request related objects.
func (t *Tracker) NewSession(ctx context.Context, sink KubernetesEventSink, labels ...string) (KubernetesSession, error) {
	if sink == nil {
		return nil, fmt.Errorf("tracker requires an event sink")
	}
	ctx, cancel := context.WithCancel(ctx)
	o := &watchGroup{ctx: ctx, cancel: cancel, sink: sink}
	a := &attemptTracker{
		Tracker:         t,
		o:               o,
		executionLabels: slices.Clone(labels),
		wake:            make(chan struct{}, 1),
		targets:         map[TrackedLookup]types.UID{},
		collections:     map[string]bool{},
		errors:          map[TrackedLookup]string{},
	}
	return &Session{tracker: a}, nil
}

// Start establishes baselines before returning and keeps watching until Close.
func (s *Session) Start(namespaces []string, initial []TrackedLookup) error {
	if len(namespaces) == 0 {
		return fmt.Errorf("tracker requires workload namespaces")
	}
	for _, ns := range namespaces {
		if ns == "" {
			return fmt.Errorf("empty workload namespace")
		}
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.started {
		return fmt.Errorf("tracker session already started")
	}
	s.started = true
	a := s.tracker
	o := a.o
	ctx := o.ctx
	for _, key := range initial {
		a.add(key)
		a.read(ctx, key, true)
	}
	for _, ns := range namespaces {
		for _, c := range a.Tracker.collections {
			if c.Namespaced {
				a.scope(ns, c, "")
			}
		}
	}
	if err := ctx.Err(); err != nil {
		o.Close()
		return err
	}
	o.workers.Go(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-a.wake:
				a.refresh(ctx)
			case <-ticker.C:
				a.refresh(ctx)
			}
		}
	})
	return nil
}

// Request adds a named object to the continuously refreshed lookups.
func (s *Session) Request(target TrackedLookup) { s.tracker.add(target) }

// Track checks a discovered Kubernetes resource until the session closes.
func (s *Session) Track(ctx context.Context, resource core.Resource) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if resource.Name == "" {
		return fmt.Errorf("incomplete Kubernetes resource identity")
	}
	kind, err := s.ResolveKind(resource)
	if err != nil {
		return err
	}
	s.tracker.add(TrackedLookup{Kind: kind, Namespace: resource.Namespace, Name: resource.Name, ExpectedUID: types.UID(resource.UID), discovered: true})
	return nil
}

// ResolveKind checks the source and scope against the session's declared collections.
func (s *Session) ResolveKind(resource core.Resource) (schema.GroupVersionKind, error) {
	if err := s.tracker.o.ctx.Err(); err != nil {
		return schema.GroupVersionKind{}, err
	}
	if resource.Source != kubernetesSource || resource.Kind == "" {
		return schema.GroupVersionKind{}, fmt.Errorf("invalid Kubernetes resource source or kind")
	}
	gv, err := schema.ParseGroupVersion(resource.APIVersion)
	if err != nil || gv.Version == "" {
		return schema.GroupVersionKind{}, fmt.Errorf("invalid API version %q", resource.APIVersion)
	}
	kind := gv.WithKind(resource.Kind)
	collection, ok := s.tracker.collection(kind)
	if !ok || collection.Namespaced != (resource.Namespace != "") {
		return schema.GroupVersionKind{}, fmt.Errorf("invalid tracking scope for %s", kind)
	}
	return kind, nil
}

// Watch starts a namespaced collection watch with an optional label selector.
func (s *Session) Watch(namespace string, kind schema.GroupVersionKind, selector string) error {
	if namespace == "" {
		return fmt.Errorf("empty watch namespace")
	}
	a := s.tracker
	a.serial.Lock()
	defer a.serial.Unlock()
	c, ok := a.collection(kind)
	if !ok || !c.Namespaced {
		return fmt.Errorf("no namespaced collection declared for %s", kind)
	}
	a.scope(namespace, c, selector)
	return a.o.ctx.Err()
}

// Close stops the session and waits for its workers.
func (s *Session) Close() { s.tracker.o.Close() }

func (t *Tracker) collection(kind schema.GroupVersionKind) (Collection, bool) {
	for _, c := range t.collections {
		if c.Kind == kind {
			return c, true
		}
	}
	return Collection{}, false
}
func (a *Tracker) resource(kind schema.GroupVersionKind) (dynamic.NamespaceableResourceInterface, error) {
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
	ready := make(chan struct{})
	a.o.workers.Go(func() { a.o.follow(a.o.ctx, collection, func() { close(ready) }) })
	<-ready
}
func (a *attemptTracker) add(k TrackedLookup) {
	if k.Name == "" {
		return
	}
	a.targetMu.Lock()
	defer a.targetMu.Unlock()
	if _, exists := a.targets[k]; !exists {
		a.targets[k] = k.ExpectedUID
		select {
		case a.wake <- struct{}{}:
		default:
		}
	}
}

func (a *attemptTracker) read(ctx context.Context, k TrackedLookup, baseline bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resource, err := a.resource(k.Kind)
	if err != nil {
		a.errors[k] = err.Error()
		return
	}
	var client dynamic.ResourceInterface = resource
	if k.Namespace != "" {
		client = resource.Namespace(k.Namespace)
	}
	raw, err := client.Get(ctx, k.Name, metav1.GetOptions{})
	var obj Object
	missing := apierrors.IsNotFound(err)
	if status, ok := err.(apierrors.APIStatus); missing && ok {
		details := status.Status().Details
		missing = details != nil && details.Name == k.Name
	}
	if err == nil {
		obj, err = observeObject(k.Kind, raw, a.executionLabels...)
	}
	if err != nil && !missing {
		a.errors[k] = fmt.Sprintf("%s %s: %v", k.Kind.Kind, k.Name, err)
		return
	}
	delete(a.errors, k)
	o := a.o
	a.targetMu.Lock()
	old := a.targets[k]
	a.targetMu.Unlock()
	if old != "" && (missing || string(old) != obj.UID) {
		ref := corev1.ObjectReference{Namespace: k.Namespace, Name: k.Name, UID: old}
		ref.SetGroupVersionKind(k.Kind)
		if err := o.sink.Missing(ref, time.Now()); err != nil {
			a.errors[k] = err.Error()
			return
		}
	}
	if missing {
		if k.discovered && old == "" {
			a.errors[k] = fmt.Sprintf("%s %s: cannot resolve identity by name", k.Kind.Kind, k.Name)
		}
		return
	}
	if k.discovered {
		if k.ExpectedUID != "" && obj.UID != string(k.ExpectedUID) {
			return
		}
	} else {
		var accepted bool
		obj, accepted, err = o.sink.AcceptLookup(k, obj, baseline, old)
		if err != nil {
			a.errors[k] = err.Error()
			return
		}
		if !accepted {
			return
		}
	}
	if err := o.record(watch.Modified, obj, baseline); err != nil {
		a.errors[k] = err.Error()
		return
	}
	a.targetMu.Lock()
	a.targets[k] = types.UID(obj.UID)
	a.targetMu.Unlock()
}
func (a *attemptTracker) refresh(ctx context.Context) {
	a.serial.Lock()
	defer a.serial.Unlock()

	// New targets wake the next pass while this one performs GETs without the map lock.
	a.targetMu.Lock()
	targets := slices.Collect(maps.Keys(a.targets))
	a.targetMu.Unlock()

	var checked []uint64
	for _, key := range targets {
		if ctx.Err() != nil {
			break
		}
		a.read(ctx, key, false)
		if key.Token != 0 {
			checked = append(checked, key.Token)
		}
	}
	a.o.sink.LookupsChecked(checked, slices.Collect(maps.Values(a.errors)))
}
