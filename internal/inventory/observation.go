package inventory

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type MatchMode uint8

const (
	MatchByUID MatchMode = iota
	MatchByUniqueName
)

// A consumption link describes use of a target independently of execution ownership.
type Relationship struct {
	Target      corev1.ObjectReference
	Match       MatchMode
	Consumption bool
}

type Observation struct {
	metav1.PartialObjectMetadata
	data          runtime.Object
	boundVolume   string
	node          string //nolint:unused // Read by the resolver in the next layer.
	driver        string //nolint:unused // Read by the resolver in the next layer.
	handle        string //nolint:unused // Read by the resolver in the next layer.
	ExecutionID   string
	Relationships []Relationship
}

func (o *Observation) addRelationship(link Relationship) {
	if !slices.Contains(o.Relationships, link) {
		o.Relationships = append(o.Relationships, link)
	}
}
