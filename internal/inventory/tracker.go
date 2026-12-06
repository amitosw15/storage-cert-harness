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
	targetMu        sync.Mutex
	collections     map[string]bool
	executionLabels []string
	targets         map[TrackedLookup]types.UID
	wake            chan struct{}
	queue           workqueue.TypedInterface[TrackedLookup]
	errors          map[TrackedLookup]string
}

// Session tracks the collections and named lookups for one execution.
type Session struct {
	tracker *attemptTracker
	startMu sync.Mutex
	started bool
}

// NewSession creates a session before callbacks can request related objects.
func (t *Tracker) NewSession(ctx context.Context, sink EventSink, labels ...string) (*Session, error) {
	if sink == nil {
		return nil, fmt.Errorf("tracker requires an event sink")
	}
	ctx, cancel := context.WithCancel(ctx)
	o := &Observer{ctx: ctx, cancel: cancel, resolver: sink, unavailable: make(map[string]string)}
	a := &attemptTracker{Tracker: t, o: o, executionLabels: slices.Clone(labels), wake: make(chan struct{}, 1), targets: map[TrackedLookup]types.UID{}, collections: map[string]bool{}, errors: map[TrackedLookup]string{}, queue: workqueue.NewTyped[TrackedLookup]()}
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
		defer a.queue.ShutDown()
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

// Refresh checks the currently requested named objects synchronously.
func (s *Session) Refresh(ctx context.Context) { s.tracker.refresh(ctx) }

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
func (a *attemptTracker) add(k TrackedLookup) {
	if k.Name == "" {
		return
	}
	a.targetMu.Lock()
	defer a.targetMu.Unlock()
	if _, exists := a.targets[k]; !exists {
		a.targets[k] = ""
		a.queue.Add(k)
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
	raw, err := resource.Get(ctx, k.Name, metav1.GetOptions{})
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
	o.mu.Lock()
	defer o.mu.Unlock()
	a.targetMu.Lock()
	old := a.targets[k]
	a.targetMu.Unlock()
	if missing || (old != "" && old != obj.UID) {
		ref := corev1.ObjectReference{Name: k.Name, UID: old}
		ref.SetGroupVersionKind(k.Kind)
		if err := o.resolver.Missing(ref, time.Now()); err != nil {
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
	obj, accepted, err := o.resolver.AcceptLookup(k, obj, baseline, old)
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
	a.targetMu.Lock()
	a.targets[k] = obj.UID
	a.targetMu.Unlock()
}
func (a *attemptTracker) refresh(ctx context.Context) {
	a.serial.Lock()
	defer a.serial.Unlock()
	a.targetMu.Lock()
	for k := range a.targets {
		a.queue.Add(k)
	}
	a.targetMu.Unlock()
	for a.queue.Len() > 0 && ctx.Err() == nil {
		key, _ := a.queue.Get()
		a.read(ctx, key, false)
		a.queue.Done(key)
	}
	a.o.mu.Lock()
	a.o.resolver.SetLookupGaps(slices.Collect(maps.Values(a.errors)))
	a.o.mu.Unlock()
}
