# 0022. In-memory object inventory per test execution

- **Status:** Proposed
- **Date:** 2026-11-29
- **Tracking:** ECOPROJECT-5642

## Context

Workloads create resources whose underlying objects may outlive their parents.
An end-of-test query can miss a deleted parent that connects a survivor to the
execution. Watch events for related resources can also arrive in any order.

## Decision

Keep one in-memory ledger per execution and cluster, keyed by Kubernetes UID.
The caller supplies observations, pre-execution baseline objects, and coverage
gaps. A deletion marks the UID as deleted while retaining its record and
relationships. Baseline UIDs remain distinguishable from objects observed
during the execution.

The ledger stores records and exposes detached copies for lookup by UID or
resource name and for listing. It has no Kubernetes client and does not decide
which records belong to an execution. A separate resolver interprets the
observations, builds relationships, and attributes the resulting inventory.
The caller serializes ledger operations.

## Decision notes

An end-of-test list is simpler but can lose links through deleted parents.
The in-memory ledger preserves observed evidence and accepts data from a
kubeconfig-backed tracker or a future controller. Its memory use grows with
observed UIDs, and a process restart loses the records. Watch and lookup gaps
remain visible so callers can assess incomplete coverage.
