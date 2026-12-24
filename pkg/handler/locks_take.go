// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	gorillamux "github.com/gorilla/mux"

	"github.com/bborbe/git-rest/pkg/git"
)

// NewLocksTakeHandler returns a WithError handler for POST /api/v1/locks/{path}.
func NewLocksTakeHandler(g git.Git) libhttp.WithError {
	return libhttp.WithErrorFunc(
		func(ctx context.Context, resp http.ResponseWriter, req *http.Request) error {
			path := gorillamux.Vars(req)["path"]
			request, err := readLockRequest(ctx, resp, req)
			if err != nil {
				return err
			}
			result, err := g.TakeLock(ctx, path, request)
			if err != nil {
				var held *git.LockHeldError
				if errors.As(err, &held) {
					return sendLockHeld(ctx, resp, held)
				}
				return mapLockError(ctx, err)
			}
			return libhttp.SendJSONResponse(ctx, resp, result, http.StatusOK)
		},
	)
}

// readLockRequest reads and decodes the take request body, enforcing the files
// endpoint body-size limit.
func readLockRequest(
	ctx context.Context,
	resp http.ResponseWriter,
	req *http.Request,
) (git.LockRequest, error) {
	var request git.LockRequest
	req.Body = http.MaxBytesReader(resp, req.Body, maxBodyBytes)
	body, err := io.ReadAll(req.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return request, libhttp.WrapWithStatusCode(err, http.StatusRequestEntityTooLarge)
		}
		return request, errors.Wrap(ctx, err, "read request body")
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return request, libhttp.WrapWithStatusCode(
			errors.Wrap(ctx, err, "decode lock request"),
			http.StatusBadRequest,
		)
	}
	return request, nil
}
