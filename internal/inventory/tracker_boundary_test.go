package inventory

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

type testObservation struct {
	event    watch.EventType
	name     string
	baseline bool
}

type testSink struct {
	observations chan testObservation
	onObserve    func(testObservation)
	gaps         chan string
	missing      chan corev1.ObjectReference
	lookupGaps   chan []string
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (s *testSink) Observe(event watch.EventType, obj Object, baseline bool, _ time.Time) error {
	observation := testObservation{event: event, name: obj.Name, baseline: baseline}
	s.observations <- observation
	if s.onObserve != nil {
		s.onObserve(observation)
	}
	return nil
}
func (s *testSink) MarkGap(_ schema.GroupVersionKind, reason string) {
	if s.gaps != nil {
		s.gaps <- reason
	}
}
func (s *testSink) Missing(ref corev1.ObjectReference, _ time.Time) error {
	if s.missing != nil {
		s.missing <- ref
	}
	return nil
}
func (*testSink) AcceptLookup(_ TrackedLookup, obj Object, _ bool, _ types.UID) (Object, bool, error) {
	return obj, true, nil
}
func (*testSink) WatchStatus(string, error) {}
func (s *testSink) LookupsChecked(_ []uint64, gaps []string) {
	if s.lookupGaps != nil {
		s.lookupGaps <- gaps
	}
}

func TestWatchAndLookupSendObservationsToSink(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}}
		if r.URL.Query().Get("watch") == "true" {
			reader, writer := io.Pipe()
			go func() {
				_, _ = io.WriteString(writer, `{"type":"ADDED","object":{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"new","namespace":"work","uid":"new-uid","resourceVersion":"2"}}}`+"\n")
				<-r.Context().Done()
				_ = writer.Close()
			}()
			response.Body = reader
			return response, nil
		}
		if strings.HasSuffix(r.URL.Path, "/named") {
			response.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"named","namespace":"work","uid":"named-uid","resourceVersion":"2"}}`))
			return response, nil
		}
		response.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"ConfigMapList","metadata":{"resourceVersion":"1"},"items":[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"old","namespace":"work","uid":"old-uid","resourceVersion":"1"}}]}`))
		return response, nil
	})
	client, err := dynamic.NewForConfig(&rest.Config{Host: "https://kubernetes.invalid", Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	kind := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	c := Collection{Kind: kind, Resource: "configmaps", Namespaced: true}
	sink := &testSink{observations: make(chan testObservation, 5)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tracker := &Tracker{client: client, collections: []Collection{c}}
	session, err := tracker.NewSession(ctx, sink)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	target := TrackedLookup{Kind: kind, Name: "named", Token: 1}
	sink.onObserve = func(observation testObservation) {
		if observation.name == "new" {
			session.Request(target)
		}
	}
	if err := session.Start([]string{"work"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []testObservation{{watch.Added, "old", true}, {watch.Added, "new", false}} {
		select {
		case got := <-sink.observations:
			if got != expected {
				t.Fatalf("observation = %+v, want %+v", got, expected)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("missing observation %+v", expected)
		}
	}
	select {
	case got := <-sink.observations:
		if got != (testObservation{watch.Modified, "named", false}) {
			t.Fatalf("lookup observation = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing lookup observation")
	}
}

func TestTrackerRecoversFailedBaselineWithoutTreatingLaterObjectsAsBaseline(t *testing.T) {
	var lists atomic.Int32
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}}
		if r.URL.Query().Get("watch") == "true" {
			reader, writer := io.Pipe()
			go func() { <-r.Context().Done(); _ = writer.Close() }()
			response.Body = reader
			return response, nil
		}
		if lists.Add(1) == 1 {
			response.StatusCode = http.StatusServiceUnavailable
			response.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"ServiceUnavailable","code":503}`))
			return response, nil
		}
		response.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"ConfigMapList","metadata":{"resourceVersion":"2"},"items":[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"after-failure","namespace":"work","uid":"new-uid","resourceVersion":"2"}}]}`))
		return response, nil
	})
	client, err := dynamic.NewForConfig(&rest.Config{Host: "https://kubernetes.invalid", Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	kind := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	tracker := &Tracker{client: client, collections: []Collection{{Kind: kind, Resource: "configmaps", Namespaced: true}}}
	sink := &testSink{observations: make(chan testObservation, 2), gaps: make(chan string, 1)}
	session, err := tracker.NewSession(t.Context(), sink)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if err := session.Start([]string{"work"}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case reason := <-sink.gaps:
		if reason != "initial baseline unavailable" {
			t.Fatalf("unexpected gap %q", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing baseline gap")
	}
	select {
	case got := <-sink.observations:
		if got != (testObservation{watch.Added, "after-failure", false}) {
			t.Fatalf("recovery observation = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing recovered observation")
	}
}

func TestTrackerRegistersLookupDuringRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		reads := map[string]int{}
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			name := strings.TrimPrefix(r.URL.Path, "/api/v1/persistentvolumes/")
			reads[name]++
			if name == "pv-a" && reads[name] == 1 {
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","details":{"name":"` + name + `"},"code":404}`)),
			}, nil
		})
		client, err := dynamic.NewForConfig(&rest.Config{Host: "https://kubernetes.invalid", Transport: transport})
		if err != nil {
			t.Fatal(err)
		}
		tracker := &Tracker{client: client, collections: []Collection{{Kind: volumeKind, Resource: "persistentvolumes"}}}
		session, err := tracker.NewSession(t.Context(), &testSink{})
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		if err := session.Start([]string{"work"}, nil); err != nil {
			t.Fatal(err)
		}
		session.Request(TrackedLookup{Kind: volumeKind, Name: "pv-a", Token: 1})
		synctest.Wait()
		if reads["pv-a"] != 1 {
			t.Fatalf("expected first lookup in flight, got %v", reads)
		}
		second := TrackedLookup{Kind: volumeKind, Name: "pv-b", Token: 2}
		session.Request(second)
		session.Request(second)
		close(release)
		synctest.Wait()
		if reads["pv-a"] != 2 || reads["pv-b"] != 1 {
			t.Fatalf("expected one read per target on wake before the first tick, got %v", reads)
		}
	})
}

func TestTrackDiscoveredResourceChecksUntilMissing(t *testing.T) {
	var deleted atomic.Bool
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v1/persistentvolumes/pv-a" {
			t.Errorf("unexpected lookup path: %s", r.URL.Path)
		}
		response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}}
		if deleted.Load() {
			response.StatusCode = http.StatusNotFound
			response.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","details":{"name":"pv-a","kind":"persistentvolumes"},"code":404}`))
		} else {
			response.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"PersistentVolume","metadata":{"name":"pv-a","uid":"pv-uid"}}`))
		}
		return response, nil
	})
	client, err := dynamic.NewForConfig(&rest.Config{Host: "https://kubernetes.invalid", Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	sink := &testSink{observations: make(chan testObservation, 2), missing: make(chan corev1.ObjectReference, 2)}
	tracker := &Tracker{client: client, collections: []Collection{{Kind: volumeKind, Resource: "persistentvolumes"}}}
	session, err := tracker.NewSession(t.Context(), sink)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	resource := core.Resource{Source: "kubernetes", APIVersion: "v1", Kind: "PersistentVolume", Name: "pv-a", UID: "pv-uid"}
	var resourceTracker ResourceTracker = session
	if err := resourceTracker.Track(t.Context(), resource); err != nil {
		t.Fatal(err)
	}
	refreshSession(t.Context(), session)
	select {
	case event := <-sink.observations:
		if event.event != watch.Modified || event.name != "pv-a" {
			t.Fatalf("unexpected resource event: %+v", event)
		}
	default:
		t.Fatal("present resource was not reported")
	}
	deleted.Store(true)
	refreshSession(t.Context(), session)
	select {
	case ref := <-sink.missing:
		if ref.UID != "pv-uid" || ref.Name != "pv-a" {
			t.Fatalf("unexpected missing resource: %+v", ref)
		}
	default:
		t.Fatal("missing resource was not reported")
	}
}

func TestTrackDiscoveredResourceWithoutUID(t *testing.T) {
	var exists atomic.Bool
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}}
		if !exists.Load() {
			response.StatusCode = http.StatusNotFound
			response.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","details":{"name":"pv-a","kind":"persistentvolumes"},"code":404}`))
		} else {
			response.Body = io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"PersistentVolume","metadata":{"name":"pv-a","uid":"pv-uid"}}`))
		}
		return response, nil
	})
	client, err := dynamic.NewForConfig(&rest.Config{Host: "https://kubernetes.invalid", Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	sink := &testSink{observations: make(chan testObservation, 2), missing: make(chan corev1.ObjectReference, 2), lookupGaps: make(chan []string, 3)}
	tracker := &Tracker{client: client, collections: []Collection{{Kind: volumeKind, Resource: "persistentvolumes"}}}
	session, err := tracker.NewSession(t.Context(), sink)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	resource := core.Resource{Source: "kubernetes", APIVersion: "v1", Kind: "PersistentVolume", Name: "pv-a"}
	if err := session.Track(t.Context(), resource); err != nil {
		t.Fatal(err)
	}
	refreshSession(t.Context(), session)
	if gaps := <-sink.lookupGaps; len(gaps) != 1 {
		t.Fatalf("missing UID and name lookup should report a gap: %v", gaps)
	}
	exists.Store(true)
	refreshSession(t.Context(), session)
	if gaps := <-sink.lookupGaps; len(gaps) != 0 {
		t.Fatalf("resolved lookup should clear its gap: %v", gaps)
	}
	select {
	case <-sink.observations:
	default:
		t.Fatal("resolved resource was not reported")
	}
	exists.Store(false)
	refreshSession(t.Context(), session)
	select {
	case ref := <-sink.missing:
		if ref.UID != "pv-uid" {
			t.Fatalf("missing resource UID = %q", ref.UID)
		}
	default:
		t.Fatal("resolved resource was not reported missing")
	}
}
