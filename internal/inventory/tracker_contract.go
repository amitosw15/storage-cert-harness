package inventory

import (
	"context"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

// ResourceTracker lets discovery request tracking by resource identity.
type ResourceTracker interface {
	Track(context.Context, core.Resource) error
}

// KubernetesSessionFactory creates independent tracking sessions for sequential attempts.
type KubernetesSessionFactory interface {
	NewSession(context.Context, KubernetesEventSink, ...string) (KubernetesSession, error)
}

// KubernetesSession runs workload watches and named lookups for one attempt.
type KubernetesSession interface {
	ResourceTracker
	Start([]string, []TrackedLookup) error
	ResolveKind(core.Resource) (schema.GroupVersionKind, error)
	Watch(string, schema.GroupVersionKind, string) error
	// Request registers a target without waiting for a lookup or calling the sink.
	Request(TrackedLookup)
	Close()
}

// TrackedLookup identifies a named Kubernetes object and its lookup request.
type TrackedLookup struct {
	Kind        schema.GroupVersionKind
	Namespace   string
	Name        string
	Token       uint64
	ExpectedUID types.UID
	discovered  bool
}

// KubernetesEventSink receives native tracker callbacks before translation.
type KubernetesEventSink interface {
	Observe(watch.EventType, KubernetesObject, bool, time.Time) error
	MarkGap(schema.GroupVersionKind, string)
	Missing(corev1.ObjectReference, time.Time) error
	AcceptLookup(TrackedLookup, KubernetesObject, bool, types.UID) (KubernetesObject, bool, error)
	WatchStatus(string, error)
	LookupsChecked(tokens []uint64, gaps []string)
}
