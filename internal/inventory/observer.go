package inventory

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/pager"
	retrywatch "k8s.io/client-go/tools/watch"
	"k8s.io/utils/ptr"
)

// Collection identifies a Kubernetes list/watch endpoint and the kind in its items.
type Collection struct {
	Kind     schema.GroupVersionKind
	Resource string
}

// Observer shares a plan’s collection watches across its execution inventories.
type Observer struct {
	tracker      *attemptTracker
	changed      chan struct{}
	collections  []collection
	first        *ExecutionInventory
	ctx          context.Context
	mu           sync.Mutex
	ledgers      map[string]*Ledger
	unavailable  map[string]string
	baselineGaps map[schema.GroupVersionKind]string
	cancel       context.CancelFunc
	workers      sync.WaitGroup
}

// ExecutionInventory provides read-only snapshots for one execution on the observer.
type ExecutionInventory struct {
	observer *Observer
	ledger   *Ledger
}

// Start waits for every initial baseline attempt before allowing workload creation.
func Start(ctx context.Context, kubeconfig, executionID string, resources []Collection) (*Observer, error) {
	if executionID == "" || len(resources) == 0 {
		return nil, errors.New("inventory requires an execution ID and collections")
	}
	config, err := kube.Config(kubeconfig)
	if err != nil {
		return nil, err
	}
	// Allow the initial LIST and WATCH for each collection in one burst.
	config.Burst = max(config.Burst, 2*len(resources))
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	seen := map[Collection]bool{}
	for _, r := range resources {
		if r.Kind.Empty() || r.Resource == "" || seen[r] {
			return nil, fmt.Errorf("invalid or duplicate inventory collection %v", r)
		}
		seen[r] = true
	}
	ctx, cancel := context.WithCancel(ctx)
	first := New(executionID)
	o := &Observer{changed: make(chan struct{}), ctx: ctx, ledgers: map[string]*Ledger{executionID: first}, cancel: cancel, unavailable: map[string]string{}}
	o.baselineGaps = make(map[schema.GroupVersionKind]string)
	o.first = &ExecutionInventory{o, first}
	var ready sync.WaitGroup
	for _, r := range resources {
		c := collection{client: client.Resource(r.Kind.GroupVersion().WithResource(r.Resource)), Collection: r}
		o.collections = append(o.collections, c)
		ready.Add(1)
		o.workers.Go(func() {
			o.follow(ctx, c, ready.Done)
		})
	}
	ready.Wait()
	if err := ctx.Err(); err != nil {
		o.Close()
		return nil, err
	}
	return o, nil
}

func (o *Observer) Close() {
	o.cancel()
	o.workers.Wait()
}

// BeginExecution excludes already observed live UIDs and keeps earlier executions listening for late events.
func (o *Observer) BeginExecution(id string) (*ExecutionInventory, error) {
	if id == "" {
		return nil, errors.New("inventory requires an execution ID")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.ctx.Err(); err != nil {
		return nil, err
	}
	if _, exists := o.ledgers[id]; exists {
		return nil, fmt.Errorf("execution ID %q already registered", id)
	}
	l := New(id)
	for _, record := range o.first.ledger.objects {
		if !record.Deleted {
			if err := l.Seed(record.Object, record.LastSeen); err != nil {
				return nil, err
			}
		}
	}
	// Only gaps that still overlap this execution belong in its ledger.
	maps.Copy(l.gaps, o.baselineGaps)
	o.ledgers[id] = l
	return &ExecutionInventory{o, l}, nil
}

// Snapshot returns the inventory for the execution passed to Start.
func (o *Observer) Snapshot() Snapshot { return o.first.Snapshot() }

func (e *ExecutionInventory) Snapshot() Snapshot {
	o := e.observer
	o.mu.Lock()
	defer o.mu.Unlock()
	return e.snapshotLocked()
}
func (e *ExecutionInventory) snapshotLocked() Snapshot {
	o := e.observer
	s := e.ledger.Snapshot()
	for r, reason := range o.unavailable {
		s.Gaps = append(s.Gaps, r+": "+reason)
	}
	sort.Strings(s.Gaps)
	return s
}

type collection struct {
	scopeName string
	selector  string
	client    dynamic.ResourceInterface
	Collection
}

func (c collection) description() string {
	if c.scopeName != "" {
		return c.Kind.String() + " in " + c.scopeName
	}
	return c.Kind.String()
}

func (c collection) list(ctx context.Context) (map[types.UID]Object, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result := map[types.UID]Object{}
	var rv string
	pages := pager.New(func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
		page, err := c.client.List(ctx, opts)
		if err != nil {
			return nil, err
		}
		expectedList := c.Kind.GroupVersion().WithKind(c.Kind.Kind + "List")
		if page.GroupVersionKind() != expectedList || page.GetResourceVersion() == "" || (rv != "" && rv != page.GetResourceVersion()) {
			return nil, fmt.Errorf("invalid %s list envelope", c.Kind)
		}
		rv = page.GetResourceVersion()
		return page, nil
	})
	err := pages.EachListItem(ctx, metav1.ListOptions{Limit: 250, LabelSelector: c.selector}, func(obj runtime.Object) error {
		item, err := FromObject(c.Kind, obj)
		if err != nil {
			return err
		}
		result[item.UID] = item
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return result, rv, nil
}

var errExpired = errors.New("watch resource version expired")

func (o *Observer) watch(ctx context.Context, c collection, version *string, accept func(watch.EventType, Object) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	source := &cache.ListWatch{WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
		opts.LabelSelector = c.selector
		opts.TimeoutSeconds = ptr.To(int64(90))
		stream, err := c.client.Watch(ctx, opts)
		if ctx.Err() != nil {
			return stream, err
		}
		// RetryWatcher retries an HTTP 410 during setup, but recovery requires a new list.
		if apierrors.IsGone(err) || apierrors.IsResourceExpired(err) {
			cancel(errExpired)
		}
		o.mu.Lock()
		if err != nil {
			o.unavailable[c.description()] = err.Error()
		} else {
			delete(o.unavailable, c.description())
		}
		o.mu.Unlock()
		return stream, err
	}}
	stream, err := retrywatch.NewRetryWatcherWithContext(ctx, *version, source)
	if err != nil {
		return err
	}
	defer func() {
		stream.Stop()
		<-stream.Done()
	}()
	for event := range stream.ResultChan() {
		if event.Type == watch.Error {
			err := apierrors.FromObject(event.Object)
			if apierrors.IsGone(err) || apierrors.IsResourceExpired(err) {
				return errExpired
			}
			return fmt.Errorf("watch error for %s: %s", c.Kind, apierrors.ReasonForError(err))
		}
		item, err := FromObject(c.Kind, event.Object)
		if err != nil {
			return err
		}
		if err := accept(event.Type, item); err != nil {
			return err
		}
		*version = item.ResourceVersion
	}
	return context.Cause(ctx)
}

// record receives observations while the collection worker holds the observer lock.
func (o *Observer) record(event watch.EventType, item Object, seed bool) error {
	at := time.Now()
	// Each ledger may append different historical links to the same decoded event.
	item.OwnerReferences = slices.Clip(item.OwnerReferences)
	item.relationships = slices.Clip(item.relationships)
	for _, l := range o.ledgers {
		var err error
		if seed {
			err = l.Seed(item, at)
		} else {
			err = l.Observe(event, item, at)
		}
		if err != nil {
			return err
		}
	}
	if o.tracker != nil && !seed {
		o.tracker.observe(item)
	}
	if o.changed != nil {
		close(o.changed)
		o.changed = nil
	}
	return nil
}

func (o *Observer) markGap(kind schema.GroupVersionKind, reason string) {
	o.baselineGaps[kind] = reason
	for _, l := range o.ledgers {
		l.MarkGap(kind, reason)
	}
}

func (o *Observer) follow(ctx context.Context, c collection, ready func()) {
	var version string
	var current map[types.UID]Object
	first := true
	accept := func(event watch.EventType, item Object) error {
		o.mu.Lock()
		defer o.mu.Unlock()
		if err := o.record(event, item, false); err != nil {
			return err
		}
		delete(o.unavailable, c.description())
		if event == watch.Deleted {
			delete(current, item.UID)
		} else {
			current[item.UID] = item
		}
		return nil
	}
	for ctx.Err() == nil || first {
		var err error
		if version == "" {
			var fresh map[types.UID]Object
			fresh, version, err = c.list(ctx)
			o.mu.Lock()
			if err == nil {
				initial := current == nil
				for _, item := range fresh {
					if initial {
						err = o.record(watch.Added, item, true)
					} else {
						event := watch.Added
						if _, exists := current[item.UID]; exists {
							event = watch.Modified
						}
						err = o.record(event, item, false)
					}
					if err != nil {
						break
					}
				}
				if err == nil {
					for uid, item := range current {
						if _, exists := fresh[uid]; !exists {
							_ = o.record(watch.Deleted, item, false)
						}
					}
					current = fresh
					delete(o.baselineGaps, c.Kind)
					delete(o.unavailable, c.description())
				}
			}
			if err != nil {
				version = ""
				o.unavailable[c.description()] = err.Error()
				if first {
					o.markGap(c.Kind, "initial baseline unavailable")
				}
			}
			o.mu.Unlock()
			if first {
				first = false
				ready()
			}
		}
		if err == nil && ctx.Err() == nil {
			err = o.watch(ctx, c, &version, accept)
			o.mu.Lock()
			if ctx.Err() != nil {
				o.mu.Unlock()
				return
			}
			if errors.Is(err, errExpired) {
				o.markGap(c.Kind, errExpired.Error())
				version = ""
			}
			if err != nil {
				o.unavailable[c.description()] = err.Error()
			} else {
				delete(o.unavailable, c.description())
			}
			o.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}
