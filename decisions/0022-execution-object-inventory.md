# 0022. In-memory object inventory per test execution

- **Status:** Proposed
- **Date:** 2026-11-29
- **Tracking:** ECOPROJECT-5642

## Context

A storage test can create a PVC whose PV and VolumeAttachment outlive it. By
the time the test finishes, a cluster query can find a surviving attachment
but miss the deleted claim that connects it to the execution. Separate
resource watches can also deliver a child before its parent.

## Decision

Keep one in-memory ledger per execution on one cluster, keyed by Kubernetes
UID. The caller seeds it with the pre-execution list and supplies watch events
and observation gaps. Seeded UIDs stay excluded. A deletion marks the UID as
deleted and preserves its evidence so later observations can complete a chain.
A read-only snapshot reports attributed history, survivors and gaps.

Use the execution ID label on cluster-scoped roots, including the test
namespace. Attribute dependents through namespace membership, valid Kubernetes
owner references or storage bindings. A PV's claim reference and a snapshot
content's snapshot reference require a matching UID. Preserve those links
across rebinding. A Pod's use of a PVC records consumption separately from
evidence that the run created it.

A VolumeAttachment identifies its PV by name. A name-only link requires one
matching UID in the observed collection. If a later PV observation makes that
match ambiguous, report the ambiguity and exclude an attachment whose only
evidence was that name. Report permanent watch gaps so readers can assess
inventory completeness.

## Decision notes

### Options considered

- An end-of-test list is simple but loses evidence from deleted parents.
- An execution-scoped ledger preserves that evidence and can run inside the
  harness using its kubeconfig.
- A dedicated controller could use the same attribution rules and would add
  deployment and lifecycle management to the initial implementation.

### Consequences

The caller owns cluster access and serializes ledger operations. A future
controller can supply observations through the same interface. Memory use
grows with the UIDs and relationships observed during the execution, and a
process restart loses that history. Cleanup needs a separate decision about
whether a survivor, such as a rebound PV, is safe to delete.
