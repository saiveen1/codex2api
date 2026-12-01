package proxy

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

// wsBusyAcquireError carries local pool evidence, never an upstream session or request ID.
type wsBusyAcquireError struct {
	ConnectionID string `json:"connection_id,omitempty"`
	Holder       string `json:"holder"`
	Overflow     string `json:"overflow"`
	maxWait      time.Duration
}

func (e *wsBusyAcquireError) Error() string {
	return fmt.Sprintf("acquire websocket connection timed out after %s waiting for busy session", e.maxWait)
}

func NewWSBusyAcquireError(maxWait time.Duration, connectionID, holder, overflow string) error {
	id, err := strconv.ParseUint(connectionID, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != connectionID {
		connectionID = ""
	}
	switch holder {
	case "business", "intelligence_check":
	default:
		holder = "unknown"
	}
	switch overflow {
	case "disabled", "not_attempted", "slots_busy", "binding_protected", "capacity", "dial_failed", "lease_failed", "mixed", "overflow_lane":
	default:
		overflow = "unknown"
	}
	return &wsBusyAcquireError{connectionID, holder, overflow, maxWait}
}

func wsBusyEvidence(err error) *wsBusyAcquireError {
	var evidence *wsBusyAcquireError
	if errors.As(err, &evidence) {
		return evidence
	}
	return nil
}
