package node

import (
	"errors"
	"fmt"
)

var (
	ErrInvalidInput       = errors.New("invalid node request")
	ErrUnknownTunnel      = errors.New("unknown tunnel")
	ErrAllocationMismatch = errors.New("usage event does not match allocation")
)

// HTTPStatusError carries only the status, never credentials or response bodies.
type HTTPStatusError struct {
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("internal node API returned HTTP %d", e.StatusCode)
}
