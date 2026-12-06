package inventory

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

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
	Kind       schema.GroupVersionKind
	Resource   string
	Namespaced bool
}

// Observer shares a plan’s collection watches across its execution inventories.
type Observer struct {
	tracker     *attemptTracker
	resolver    observationSink
	changed     chan struct{}
	collections []collection
	ctx         context.Context
	mu          sync.Mutex
	unavailable map[string]string
	cancel      context.CancelFunc
	workers     sync.WaitGroup
}

func (o *Observer) Close() {
	o.cancel()
	o.workers.Wait()
}

type collection struct {
	scopeName       string
	selector        string
	executionLabels []string
	client          dynamic.ResourceInterface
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
		item, err := observeObject(c.Kind, obj, c.executionLabels...)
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
var errWatchEvent = errors.New("watch event could not be processed")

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
		item, err := observeObject(c.Kind, event.Object, c.executionLabels...)
		if err != nil {
			return fmt.Errorf("%w: %v", errWatchEvent, err)
		}
		if err := accept(event.Type, item); err != nil {
			return fmt.Errorf("%w: %v", errWatchEvent, err)
		}
		*version = item.ResourceVersion
	}
	return context.Cause(ctx)
}

// record receives observations while the collection worker holds the observer lock.
func (o *Observer) record(event watch.EventType, item Object, seed bool) error {
	if err := o.resolver.observe(event, item, seed, time.Now()); err != nil {
		return err
	}
	if o.changed != nil {
		close(o.changed)
		o.changed = nil
	}
	return nil
}

func (o *Observer) markGap(kind schema.GroupVersionKind, reason string) {
	o.resolver.markGap(kind, reason)
}

// reconcile updates records from a collection list while holding the observer lock.
func (o *Observer) reconcile(current, fresh map[types.UID]Object, baseline bool) error {
	for _, item := range fresh {
		event := watch.Added
		if _, exists := current[item.UID]; exists {
			event = watch.Modified
		}
		if err := o.record(event, item, baseline); err != nil {
			return err
		}
	}
	for uid, item := range current {
		if _, exists := fresh[uid]; !exists {
			if err := o.record(watch.Deleted, item, false); err != nil {
				return err
			}
		}
	}
	return nil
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
				err = o.reconcile(current, fresh, first && current == nil)
				if err == nil {
					current = fresh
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
			if errors.Is(err, errWatchEvent) {
				o.markGap(c.Kind, err.Error())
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
