// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"net/http"

	libhttp "github.com/bborbe/http"
	gorillamux "github.com/gorilla/mux"

	"github.com/bborbe/git-rest/pkg/git"
)

// NewLocksReadHandler returns a WithError handler for GET /api/v1/locks/{path}.
func NewLocksReadHandler(g git.Git) libhttp.WithError {
	return libhttp.WithErrorFunc(
		func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
			path := gorillamux.Vars(req)["path"]
			state, err := g.ReadLock(ctx, path)
			if err != nil {
				return mapLockError(ctx, err)
			}
			return libhttp.SendJSONResponse(ctx, resp, state, http.StatusOK)
		},
	)
}
