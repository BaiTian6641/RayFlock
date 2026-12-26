// SPDX-License-Identifier: Apache-2.0
package protocol

import "errors"

// Sentinel errors shared across all RayFlock packages.
var (
	ErrNotFound          = errors.New("not found")
	ErrConflict          = errors.New("conflict")
	ErrStaleLease        = errors.New("stale lease generation or token")
	ErrUnauthorized      = errors.New("unauthorized")
	ErrForbidden         = errors.New("forbidden")
	ErrChecksumMismatch  = errors.New("sha256 checksum mismatch")
	ErrInvalidPath       = errors.New("invalid virtual path")
	ErrPathCaseCollision = errors.New("case-insensitive virtual path collision")
	ErrInvalidRequest    = errors.New("invalid request")
	ErrQuotaExceeded     = errors.New("quota exceeded")
	ErrWorkerQuarantined = errors.New("worker quarantined for job")
	ErrInvalidFrame      = errors.New("invalid RFVF binary frame")
	ErrUnsupportedCodec  = errors.New("unsupported codec")
)

// APIError is the wire JSON error envelope returned by REST endpoints.
type APIError struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func (e *APIError) Error() string {
	return e.Code + ": " + e.Message
}
