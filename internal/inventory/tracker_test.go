package inventory

import "context"

// Drive a real tracker pass in tests without waiting for the one-second ticker.
func refreshSession(ctx context.Context, session KubernetesSession) {
	session.(*Session).tracker.refresh(ctx)
}
