package inventory

import (
	"fmt"
	"io"
)

const (
	statePresent     = "present"
	stateDeleted     = "deleted"
	stateTerminating = "terminating"
)

// WriteReport lists every attributed UID and its last observed state at execution finish.
func (s Snapshot) WriteReport(w io.Writer) error {
	deleted := len(s.History) - len(s.Survivors)
	if _, err := fmt.Fprintf(w, "created=%d deleted=%d present=%d gaps=%d\n", len(s.History), deleted, len(s.Survivors), len(s.Gaps)); err != nil {
		return err
	}
	for _, r := range s.History {
		state := statePresent
		if r.Deleted {
			state = stateDeleted
		} else if r.DeletionTimestamp != nil {
			state = stateTerminating
		}
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s", r.Kind, r.Namespace, r.Name, r.UID, state); err != nil {
			return err
		}
		for _, ref := range r.Consumes {
			if _, err := fmt.Fprintf(w, "\tuses=%s/%s/%s", ref.Kind, ref.Namespace, ref.Name); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
	}
	for _, gap := range s.Gaps {
		if _, err := fmt.Fprintf(w, "coverage gap: %s\n", gap); err != nil {
			return err
		}
	}
	return nil
}
