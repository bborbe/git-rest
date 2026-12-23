// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	gorillamux "github.com/gorilla/mux"

	"github.com/bborbe/git-rest/pkg/git"
)

// NewLocksReleaseHandler returns a WithError handler for
// DELETE /api/v1/locks/{path}?lock_id=<id>.
func NewLocksReleaseHandler(g git.Git) libhttp.WithError {
	return libhttp.WithErrorFunc(
		func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
			path := gorillamux.Vars(req)["path"]
			lockID := req.URL.Query().Get("lock_id")
			if lockID == "" {
				return libhttp.WrapWithStatusCode(
					errors.New(ctx, "lock_id must not be empty"),
					http.StatusBadRequest,
				)
			}
			result, err := g.ReleaseLock(ctx, path, lockID)
			if err != nil {
				return mapLockError(ctx, err)
			}
			return libhttp.SendJSONResponse(ctx, resp, result, http.StatusOK)
		},
	)
}
