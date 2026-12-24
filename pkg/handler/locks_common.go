// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"

	"github.com/bborbe/git-rest/pkg/git"
)

// Lock endpoint JSON error codes.
const (
	ErrorCodeMissingFrontmatter = "MISSING_FRONTMATTER"
	ErrorCodeLockHeld           = "LOCK_HELD"
	ErrorCodeLockConflict       = "LOCK_CONFLICT"
	ErrorCodeLockIDMismatch     = "LOCK_ID_MISMATCH"
)

// lockErrorDetails is the nested error object of a lock error response.
type lockErrorDetails struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// lockHeldResponse is the 409 body for a blocked lock take: the standard error
// object plus the blocking lock's fields.
type lockHeldResponse struct {
	Error          lockErrorDetails `json:"error"`
	LockID         string           `json:"lock_id"`
	LockValidUntil string           `json:"lock_valid_until"`
	LockKeys       []string         `json:"lock_keys"`
}

// mapLockError translates a git lock failure into the HTTP status contract.
func mapLockError(ctx context.Context, err error) error {
	if errors.Is(err, git.ErrInvalidPath) || errors.Is(err, git.ErrInvalidLockRequest) {
		return libhttp.WrapWithStatusCode(err, http.StatusBadRequest)
	}
	if errors.Is(err, git.ErrNotFound) {
		return libhttp.WrapWithStatusCode(err, http.StatusNotFound)
	}
	if errors.Is(err, git.ErrMissingFrontmatter) {
		return libhttp.WrapWithCode(
			err,
			ErrorCodeMissingFrontmatter,
			http.StatusUnprocessableEntity,
		)
	}
	if errors.Is(err, git.ErrLockFieldsReadonly) {
		return libhttp.WrapWithCode(
			err,
			ErrorCodeLockFieldsReadonly,
			http.StatusUnprocessableEntity,
		)
	}
	if errors.Is(err, git.ErrLockIDMismatch) {
		return libhttp.WrapWithCode(err, ErrorCodeLockIDMismatch, http.StatusConflict)
	}
	if errors.Is(err, git.ErrLockConflict) {
		return libhttp.WrapWithCode(err, ErrorCodeLockConflict, http.StatusConflict)
	}
	if errors.Is(err, git.ErrNoRemote) || errors.Is(err, git.ErrLockUnavailable) {
		return libhttp.WrapWithStatusCode(err, http.StatusServiceUnavailable)
	}
	return errors.Wrap(ctx, err, "lock request")
}

// sendLockHeld writes the LOCK_HELD 409 body carrying the blocking lock fields.
func sendLockHeld(
	ctx context.Context,
	resp http.ResponseWriter,
	held *git.LockHeldError,
) error {
	keys := held.LockKeys
	if keys == nil {
		keys = []string{}
	}
	body := lockHeldResponse{
		Error: lockErrorDetails{
			Code:    ErrorCodeLockHeld,
			Message: held.Error(),
		},
		LockID:         held.LockID,
		LockValidUntil: held.LockValidUntil,
		LockKeys:       keys,
	}
	return libhttp.SendJSONResponse(ctx, resp, body, http.StatusConflict)
}
