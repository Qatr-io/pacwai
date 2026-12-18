// Package org implements the identity & organization domain: users, PATs,
// workspaces, teams, memberships, SSO group bindings, and workspace scope
// resolution.
package org

import (
	"errors"
	"fmt"
	"net/http"
)

// Kind classifies domain errors for HTTP mapping.
type Kind int

const (
	// ErrNotFound → 404. Also used for out-of-scope access (do not reveal).
	ErrNotFound Kind = iota
	// ErrNoContext → 409. A scoped route received no workspace context.
	ErrNoContext
	// ErrConflict → 409. Duplicate resource.
	ErrConflict
	// ErrInvalid → 422. Domain constraint violated.
	ErrInvalid
	// ErrForbidden → 403. Authenticated but not allowed.
	ErrForbidden
)

// ErrNotFoundf builds a 404 domain error.
func ErrNotFoundf(format string, args ...any) error { return ErrNotFound.newf(format, args...) }

// ErrInvalidf builds a 422 domain error.
func ErrInvalidf(format string, args ...any) error { return ErrInvalid.newf(format, args...) }

// ErrForbiddenf builds a 403 domain error.
func ErrForbiddenf(format string, args ...any) error { return ErrForbidden.newf(format, args...) }

// ErrConflictf builds a 409 domain error.
func ErrConflictf(format string, args ...any) error { return ErrConflict.newf(format, args...) }

// ErrNoContextf builds a 409 no-context domain error.
func ErrNoContextf(format string, args ...any) error { return ErrNoContext.newf(format, args...) }

// Error is a domain error carrying an HTTP kind.
type Error struct {
	Kind    Kind
	Message string
}

func (e *Error) Error() string { return e.Message }

// HTTPStatus maps a domain error kind to its status code.
func (e *Error) HTTPStatus() int {
	switch e.Kind {
	case ErrNotFound:
		return http.StatusNotFound
	case ErrNoContext, ErrConflict:
		return http.StatusConflict
	case ErrInvalid:
		return http.StatusUnprocessableEntity
	case ErrForbidden:
		return http.StatusForbidden
	}
	return http.StatusInternalServerError
}

func (k Kind) newf(format string, args ...any) *Error {
	return &Error{Kind: k, Message: fmt.Sprintf(format, args...)}
}

// IsNotFound reports whether err is a domain not-found error.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == ErrNotFound
}

// IsNoContext reports whether err is a domain no-context error.
func IsNoContext(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == ErrNoContext
}
