package inventory

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
func (*testSink) Missing(corev1.ObjectReference, time.Time) error { return nil }
func (*testSink) AcceptLookup(_ TrackedLookup, obj Object, _ bool, _ types.UID) (Object, bool, error) {
	return obj, true, nil
}
func (*testSink) SetLookupGaps([]string) {}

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
