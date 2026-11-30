package domain

import (
	"errors"
	"fmt"
)

// Sentinel validation errors. Callers match them with errors.Is and can use
// errors.As to reach the *ValidationError carrying the field name.
var (
	ErrMissingID          = errors.New("id is required")
	ErrMissingNamespace   = errors.New("namespace is required")
	ErrMissingField       = errors.New("required field is missing")
	ErrMissingRecordedAt  = errors.New("recorded_at is required")
	ErrMissingEvidence    = errors.New("evidence span is required")
	ErrInvalidEvidence    = errors.New("evidence span is invalid")
	ErrMissingSubject     = errors.New("claim subject is required")
	ErrMissingPredicate   = errors.New("claim predicate is required")
	ErrMissingObject      = errors.New("claim object entity or literal is required")
	ErrAmbiguousObject    = errors.New("claim object must be an entity or a literal, not both")
	ErrInvalidKind        = errors.New("invalid kind")
	ErrInvalidFactClass   = errors.New("fact_class must be state or evergreen")
	ErrInvalidStatus      = errors.New("invalid status")
	ErrInvalidPolarity    = errors.New("invalid polarity")
	ErrInvalidTrust       = errors.New("invalid trust")
	ErrInvalidVisibility  = errors.New("invalid visibility")
	ErrInvalidCardinality = errors.New("invalid cardinality")
	ErrInvalidLinkType    = errors.New("invalid link type")
	ErrInvalidEventType   = errors.New("invalid memory event type")
	ErrInvalidJobKind     = errors.New("invalid job kind")
	ErrInvalidJobStatus   = errors.New("invalid job status")
	ErrInvalidPermission  = errors.New("invalid share permission")
	ErrInvalidSourceType  = errors.New("invalid source type")
	ErrInvalidEntityType  = errors.New("invalid entity type")
	ErrInvalidLiteralType = errors.New("invalid literal type")
	ErrTextTooShort       = errors.New("text is below the minimum length")
	ErrTextTooLong        = errors.New("text exceeds the maximum length")
	ErrInvalidVersion     = errors.New("version must be at least 1")
	ErrInvalidScore       = errors.New("score must be between 0 and 1")
	ErrInvalidValidity    = errors.New("validity window is inverted")
	ErrInvalidAttempts    = errors.New("attempt count is invalid")
	ErrSelfLink           = errors.New("an atom cannot link to itself")
)

// ValidationError names the field that failed validation and wraps the
// sentinel cause, so callers can use both errors.Is and errors.As.
type ValidationError struct {
	Field string
	Err   error
}

// Error implements error.
func (e *ValidationError) Error() string {
	if e == nil || e.Err == nil {
		return "domain: validation failed"
	}
	if e.Field == "" {
		return "domain: " + e.Err.Error()
	}
	return fmt.Sprintf("domain: %s: %v", e.Field, e.Err)
}

// Unwrap exposes the sentinel cause to errors.Is and errors.As.
func (e *ValidationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func invalid(field string, err error) error {
	return &ValidationError{Field: field, Err: err}
}
