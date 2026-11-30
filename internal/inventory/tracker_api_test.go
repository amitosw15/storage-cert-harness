package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

type watchRequests struct{ lists, watches, closed int }

// TrackerTestAPI serves the creation fixture through Kubernetes LIST and WATCH endpoints.
type TrackerTestAPI struct {
	mu       sync.Mutex
	reads    map[string]int
	unscoped int
	apiFixture
	changed       chan struct{}
	requests      map[schema.GroupVersionKind]watchRequests
	expireThrough map[schema.GroupVersionKind]int
	collections   []Collection
	kubeconfig    string
}

func NewTrackerTestAPI(t *testing.T, kinds ...schema.GroupVersionKind) *TrackerTestAPI {
	t.Helper()
	f := &TrackerTestAPI{reads: map[string]int{}, changed: make(chan struct{}), apiFixture: apiFixture{version: 1}, requests: make(map[schema.GroupVersionKind]watchRequests), expireThrough: make(map[schema.GroupVersionKind]int)}
	mux := http.NewServeMux()
	for _, kind := range kinds {
		resource, _ := meta.UnsafeGuessKindToResource(kind)
		prefix := "/apis/"
		if kind.Group == "" {
			prefix = "/api/"
		}
		base := prefix + kind.GroupVersion().String()
		handler := func(w http.ResponseWriter, r *http.Request) { f.serve(kind, w, r) }
		mux.HandleFunc(base+"/"+resource.Resource, handler)
		if !clusterKind(kind) {
			mux.HandleFunc(base+"/namespaces/{ns}/"+resource.Resource, handler)
		} else {
			mux.HandleFunc(base+"/"+resource.Resource+"/{name}", func(w http.ResponseWriter, r *http.Request) {
				f.mu.Lock()
				defer f.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				for _, raw := range f.live {
					obj := raw.(apiObject)
					if obj.GetObjectKind().GroupVersionKind() == kind && obj.GetName() == r.PathValue("name") {
						f.reads[string(obj.GetUID())]++
						_ = json.NewEncoder(w).Encode(obj)
						return
					}
				}
				status := apierrors.NewNotFound(resource.GroupResource(), r.PathValue("name")).ErrStatus
				status.SetGroupVersionKind(metav1.Unversioned.WithKind("Status"))
				w.WriteHeader(404)
				_ = json.NewEncoder(w).Encode(status)
			})
		}
		f.collections = append(f.collections, Collection{Kind: kind, Resource: resource.Resource})
	}
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	f.kubeconfig = filepath.Join(t.TempDir(), "kubeconfig")
	config := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: fixture\n  cluster: {server: %s}\ncontexts:\n- name: fixture\n  context: {cluster: fixture, user: fixture}\ncurrent-context: fixture\nusers:\n- name: fixture\n  user: {}\n", server.URL)
	if err := os.WriteFile(f.kubeconfig, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *TrackerTestAPI) Publish(t *testing.T, event watch.EventType, obj apiObject) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publish(t, event, obj)
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *TrackerTestAPI) Start(t *testing.T, id string) *Observer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	o, err := Start(ctx, f.kubeconfig, id, f.collections)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.Close)
	return o
}

// CheckContinuousWatches verifies the server has seen one uninterrupted stream per kind.
func (f *TrackerTestAPI) CheckContinuousWatches(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.collections {
		n := f.requests[c.Kind]
		if n.lists != 1 || n.watches != 1 || n.closed != 0 {
			t.Errorf("%s: lists=%d, watches=%d, closed=%d", c.Kind, n.lists, n.watches, n.closed)
		}
	}
}

func (f *TrackerTestAPI) ExpireWatchAndWait(t *testing.T, kind schema.GroupVersionKind) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f.mu.Lock()
	last := f.requests[kind].watches
	if last == 0 {
		f.mu.Unlock()
		t.Fatal("no active watch to expire", kind)
	}
	f.expireThrough[kind] = last
	close(f.changed)
	f.changed = make(chan struct{})
	f.mu.Unlock()
	eventually(t, ctx, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.requests[kind].watches > last
	})
}

func (f *TrackerTestAPI) serve(kind schema.GroupVersionKind, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	selector, err := labels.Parse(r.URL.Query().Get("labelSelector"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	matches := func(raw runtime.Object) bool {
		obj := raw.(apiObject)
		return selector.Matches(labels.Set(obj.GetLabels())) && obj.GetObjectKind().GroupVersionKind() == kind && (r.PathValue("ns") == "" || r.PathValue("ns") == obj.GetNamespace())
	}
	enc := json.NewEncoder(w)
	f.mu.Lock()
	if !clusterKind(kind) && r.PathValue("ns") == "" {
		f.unscoped++
	}
	if r.URL.Query().Get("watch") != "true" {
		defer f.mu.Unlock()
		n := f.requests[kind]
		n.lists++
		f.requests[kind] = n
		list := metav1.List{TypeMeta: metav1.TypeMeta{APIVersion: kind.GroupVersion().String(), Kind: kind.Kind + "List"}, ListMeta: metav1.ListMeta{ResourceVersion: strconv.Itoa(f.version)}, Items: []runtime.RawExtension{}}
		for _, obj := range f.live {
			if matches(obj) {
				list.Items = append(list.Items, runtime.RawExtension{Object: obj})
			}
		}
		_ = enc.Encode(list)
		return
	}
	n := f.requests[kind]
	n.watches++
	f.requests[kind] = n
	f.mu.Unlock()
	defer func() { f.mu.Lock(); defer f.mu.Unlock(); n := f.requests[kind]; n.closed++; f.requests[kind] = n }()
	version, err := strconv.Atoi(r.URL.Query().Get("resourceVersion"))
	if err != nil {
		http.Error(w, "invalid resourceVersion", 400)
		return
	}
	for {
		f.mu.Lock()
		if n.watches <= f.expireThrough[kind] {
			f.mu.Unlock()
			status := apierrors.NewResourceExpired("fixture watch expired").ErrStatus
			status.SetGroupVersionKind(metav1.Unversioned.WithKind("Status"))
			_ = enc.Encode(metav1.WatchEvent{Type: string(watch.Error), Object: runtime.RawExtension{Object: &status}})
			return
		}
		// Fixture RV 1 precedes the first event, whose RV is 2.
		if version < 1 || version > f.version {
			f.mu.Unlock()
			http.Error(w, "unknown resourceVersion", 400)
			return
		}
		events := slices.Clone(f.events[version-1:])
		version = f.version
		changed := f.changed
		f.mu.Unlock()
		for _, event := range events {
			if matches(event.Object) {
				if err := enc.Encode(metav1.WatchEvent{Type: string(event.Type), Object: runtime.RawExtension{Object: event.Object}}); err != nil {
					return
				}
			}
		}
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		}
	}
}

func (f *TrackerTestAPI) Kubeconfig() string { return f.kubeconfig }

func (f *TrackerTestAPI) CheckSharedWatches(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.collections {
		if n := f.requests[c.Kind]; n.watches != f.expireThrough[c.Kind]+1 {
			t.Errorf("%s opened %d watches", c.Kind, n.watches)
		}
	}
}

func (f *TrackerTestAPI) CheckScopedRequests(t *testing.T, unrelated ...types.UID) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unscoped != 0 {
		t.Errorf("received %d unscoped namespaced LIST/WATCH requests", f.unscoped)
	}
	for _, uid := range unrelated {
		if n := f.reads[string(uid)]; n != 0 {
			t.Errorf("received %d named GETs for unrelated object %s", n, uid)
		}
	}
	for k, n := range f.requests {
		if clusterKind(k) && (n.lists != 0 || n.watches != 0) {
			t.Errorf("unexpected cluster-wide request for %s: %+v", k, n)
		}
	}
}

func (f *TrackerTestAPI) WaitForRead(t *testing.T, uid string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	eventually(t, ctx, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.reads[uid] > 0 })
}
