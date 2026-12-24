// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"

	libhttp "github.com/bborbe/http"
	gorillamux "github.com/gorilla/mux"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/git-rest/mocks"
	"github.com/bborbe/git-rest/pkg/git"
	"github.com/bborbe/git-rest/pkg/handler"
)

var _ = Describe("Files lock-field guard", func() {
	var (
		fakeGit *mocks.FakeGit
		router  *gorillamux.Router
	)

	BeforeEach(func() {
		fakeGit = new(mocks.FakeGit)
		router = gorillamux.NewRouter().SkipClean(true)
		router.Handle(
			"/api/v1/files/{path:.*}",
			libhttp.NewJSONErrorHandler(handler.NewFilesPostHandler(fakeGit)),
		).Methods(http.MethodPost)
	})

	serve := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/api/v1/files/25%20Tasks/task.md",
			strings.NewReader(body),
		)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	It("returns 422 with LOCK_FIELDS_READONLY when git returns ErrLockFieldsReadonly", func() {
		fakeGit.WriteFileReturns(git.ErrLockFieldsReadonly)
		rec := serve("---\nlock_id: \"x\"\n---\nbody\n")
		Expect(rec.Code).To(Equal(http.StatusUnprocessableEntity))
		Expect(errorCodeFromBody(rec)).To(Equal(handler.ErrorCodeLockFieldsReadonly))
		Expect(handler.ErrorCodeLockFieldsReadonly).To(Equal("LOCK_FIELDS_READONLY"))
	})

	It("keeps other write errors unchanged", func() {
		fakeGit.WriteFileReturns(errWithMessage("internal git failure"))
		rec := serve("body")
		Expect(rec.Code).To(Equal(http.StatusInternalServerError))
		Expect(errorCodeFromBody(rec)).To(Equal(libhttp.ErrorCodeInternal))

		fakeGit.WriteFileReturns(git.ErrInvalidPath)
		rec = serve("body")
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
	})
})
