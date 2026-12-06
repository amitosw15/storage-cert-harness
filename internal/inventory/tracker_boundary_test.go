package inventory

import (
	"context"
	"io"
	"net/http"
	"strings"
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

type testSink struct{ observations chan testObservation }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (s *testSink) observe(event watch.EventType, obj Object, baseline bool, _ time.Time) error {
	s.observations <- testObservation{event: event, name: obj.Name, baseline: baseline}
	return nil
}
func (*testSink) markGap(schema.GroupVersionKind, string)         {}
func (*testSink) missing(corev1.ObjectReference, time.Time) error { return nil }
func (*testSink) acceptLookup(_ trackedLookup, obj Object, _ bool, _ types.UID) (Object, bool, error) {
	return obj, true, nil
}
func (*testSink) setLookupGaps([]string)                           {}
func (*testSink) requestExecution(schema.GroupVersionKind, string) {}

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
	o := &Observer{ctx: ctx, cancel: cancel, resolver: sink, unavailable: make(map[string]string)}
	a := &attemptTracker{Tracker: &Tracker{client: client, collections: []Collection{c}}, o: o, collections: make(map[string]bool), targets: make(map[trackedLookup]types.UID), errors: make(map[trackedLookup]string)}
	defer o.Close()
	a.scope("work", c, "")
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
	target := trackedLookup{kind: kind, name: "named", token: 1}
	a.targets[target] = ""
	a.read(ctx, target, false)
	select {
	case got := <-sink.observations:
		if got != (testObservation{watch.Modified, "named", false}) {
			t.Fatalf("lookup observation = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing lookup observation")
	}
}
