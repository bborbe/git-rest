// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	libhttp "github.com/bborbe/http"
	gorillamux "github.com/gorilla/mux"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/git-rest/mocks"
	"github.com/bborbe/git-rest/pkg/git"
	"github.com/bborbe/git-rest/pkg/handler"
)

func lockTarget(path string) string {
	return (&url.URL{Path: "/api/v1/locks/" + path}).String()
}

func newLockTestRouter(fakeGit *mocks.FakeGit) *gorillamux.Router {
	router := gorillamux.NewRouter().SkipClean(true)
	router.Handle(
		"/api/v1/locks/{path:.*}",
		libhttp.NewJSONErrorHandler(handler.NewLocksTakeHandler(fakeGit)),
	).Methods(http.MethodPost)
	router.Handle(
		"/api/v1/locks/{path:.*}",
		libhttp.NewJSONErrorHandler(handler.NewLocksReadHandler(fakeGit)),
	).Methods(http.MethodGet)
	router.Handle(
		"/api/v1/locks/{path:.*}",
		libhttp.NewJSONErrorHandler(handler.NewLocksReleaseHandler(fakeGit)),
	).Methods(http.MethodDelete)
	return router
}

func serveLockRequest(
	router http.Handler,
	method, target, body string,
) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func validLockBody() string {
	return `{"lock_cluster":"nuke","lock_job":"job-1","lock_id":"lock-1",` +
		`"lock_valid_until":"2099-01-01T00:00:00Z","lock_keys":["task/test"]}`
}

var _ = Describe("Lock handlers", func() {
	var (
		fakeGit *mocks.FakeGit
		router  *gorillamux.Router
	)

	BeforeEach(func() {
		fakeGit = new(mocks.FakeGit)
		router = newLockTestRouter(fakeGit)
	})

	Context("status mapping", func() {
		type statusRow struct {
			name      string
			err       error
			status    int
			errorCode string
		}
		rows := []statusRow{
			{
				name:      "invalid lock request",
				err:       git.ErrInvalidLockRequest,
				status:    http.StatusBadRequest,
				errorCode: libhttp.ErrorCodeInternal,
			},
			{
				name:      "invalid path",
				err:       git.ErrInvalidPath,
				status:    http.StatusBadRequest,
				errorCode: libhttp.ErrorCodeInternal,
			},
			{
				name:      "not found",
				err:       git.ErrNotFound,
				status:    http.StatusNotFound,
				errorCode: libhttp.ErrorCodeInternal,
			},
			{
				name:      "missing frontmatter",
				err:       git.ErrMissingFrontmatter,
				status:    http.StatusUnprocessableEntity,
				errorCode: handler.ErrorCodeMissingFrontmatter,
			},
			{
				name:      "lock id mismatch",
				err:       git.ErrLockIDMismatch,
				status:    http.StatusConflict,
				errorCode: handler.ErrorCodeLockIDMismatch,
			},
			{
				name:      "lock conflict",
				err:       git.ErrLockConflict,
				status:    http.StatusConflict,
				errorCode: handler.ErrorCodeLockConflict,
			},
			{
				name:      "no remote",
				err:       git.ErrNoRemote,
				status:    http.StatusServiceUnavailable,
				errorCode: libhttp.ErrorCodeInternal,
			},
			{
				name:      "lock unavailable",
				err:       git.ErrLockUnavailable,
				status:    http.StatusServiceUnavailable,
				errorCode: libhttp.ErrorCodeInternal,
			},
			{
				name:      "internal error",
				err:       errWithMessage("boom"),
				status:    http.StatusInternalServerError,
				errorCode: libhttp.ErrorCodeInternal,
			},
		}
		for _, row := range rows {
			row := row
			It("maps take "+row.name+" to "+http.StatusText(row.status), func() {
				fakeGit.TakeLockReturns(git.LockResult{}, row.err)
				rec := serveLockRequest(
					router,
					http.MethodPost,
					lockTarget("25 Tasks/task.md"),
					validLockBody(),
				)
				Expect(rec.Code).To(Equal(row.status))
				if row.errorCode != "" {
					Expect(errorCodeFromBody(rec)).To(Equal(row.errorCode))
				}
			})
			It("maps read "+row.name+" to "+http.StatusText(row.status), func() {
				fakeGit.ReadLockReturns(git.LockState{}, row.err)
				rec := serveLockRequest(router, http.MethodGet, lockTarget("25 Tasks/task.md"), "")
				Expect(rec.Code).To(Equal(row.status))
				if row.errorCode != "" {
					Expect(errorCodeFromBody(rec)).To(Equal(row.errorCode))
				}
			})
			It("maps release "+row.name+" to "+http.StatusText(row.status), func() {
				fakeGit.ReleaseLockReturns(git.LockReleaseResult{}, row.err)
				target := lockTarget("25 Tasks/task.md") + "?lock_id=lock-1"
				rec := serveLockRequest(router, http.MethodDelete, target, "")
				Expect(rec.Code).To(Equal(row.status))
				if row.errorCode != "" {
					Expect(errorCodeFromBody(rec)).To(Equal(row.errorCode))
				}
			})
		}
	})

	It("answers 400 for an invalid take body", func() {
		rec := serveLockRequest(router, http.MethodPost, lockTarget("25 Tasks/task.md"), `{`)
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		Expect(fakeGit.TakeLockCallCount()).To(Equal(0))
	})

	It("answers 413 for a take body over the limit", func() {
		body := strings.Repeat("a", 10*1024*1024+1)
		rec := serveLockRequest(router, http.MethodPost, lockTarget("25 Tasks/task.md"), body)
		Expect(rec.Code).To(Equal(http.StatusRequestEntityTooLarge))
		Expect(fakeGit.TakeLockCallCount()).To(Equal(0))
	})

	It("answers 400 for a release without lock_id before calling git", func() {
		rec := serveLockRequest(router, http.MethodDelete, lockTarget("25 Tasks/task.md"), "")
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		Expect(fakeGit.ReleaseLockCallCount()).To(Equal(0))
	})

	It("writes the LOCK_HELD body with the blocking lock fields", func() {
		fakeGit.TakeLockReturns(git.LockResult{}, &git.LockHeldError{
			LockID:         "other-lock",
			LockValidUntil: "2099-01-01T00:00:00Z",
			LockKeys:       []string{"task/other", "pr/o/r/1"},
		})
		rec := serveLockRequest(
			router,
			http.MethodPost,
			lockTarget("25 Tasks/task.md"),
			validLockBody(),
		)
		Expect(rec.Code).To(Equal(http.StatusConflict))
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
			LockID         string   `json:"lock_id"`
			LockValidUntil string   `json:"lock_valid_until"`
			LockKeys       []string `json:"lock_keys"`
		}
		Expect(json.Unmarshal(rec.Body.Bytes(), &body)).To(Succeed())
		Expect(body.Error.Code).To(Equal(handler.ErrorCodeLockHeld))
		Expect(body.LockID).To(Equal("other-lock"))
		Expect(body.LockValidUntil).To(Equal("2099-01-01T00:00:00Z"))
		Expect(body.LockKeys).To(Equal([]string{"task/other", "pr/o/r/1"}))
	})

	It("returns the take response shape", func() {
		fakeGit.TakeLockReturns(git.LockResult{
			LockID:         "lock-1",
			LockValidUntil: "2099-01-01T00:00:00Z",
			Status:         "in_progress",
			Phase:          "execution",
			HeadSHA:        "abc123",
		}, nil)
		rec := serveLockRequest(
			router,
			http.MethodPost,
			lockTarget("25 Tasks/task.md"),
			validLockBody(),
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		var body map[string]string
		Expect(json.Unmarshal(rec.Body.Bytes(), &body)).To(Succeed())
		Expect(body).To(Equal(map[string]string{
			"lock_id":          "lock-1",
			"lock_valid_until": "2099-01-01T00:00:00Z",
			"status":           "in_progress",
			"phase":            "execution",
			"head_sha":         "abc123",
		}))
		_, path, _ := fakeGit.TakeLockArgsForCall(0)
		Expect(path).To(Equal("25 Tasks/task.md"))
	})

	It("returns the release response shape", func() {
		fakeGit.ReleaseLockReturns(git.LockReleaseResult{HeadSHA: "def456"}, nil)
		target := lockTarget("25 Tasks/task.md") + "?lock_id=lock-1"
		rec := serveLockRequest(router, http.MethodDelete, target, "")
		Expect(rec.Code).To(Equal(http.StatusOK))
		var body map[string]string
		Expect(json.Unmarshal(rec.Body.Bytes(), &body)).To(Succeed())
		Expect(body).To(Equal(map[string]string{"head_sha": "def456"}))
		_, path, lockID := fakeGit.ReleaseLockArgsForCall(0)
		Expect(path).To(Equal("25 Tasks/task.md"))
		Expect(lockID).To(Equal("lock-1"))
	})

	It("returns only the six read fields", func() {
		fakeGit.ReadLockReturns(git.LockState{
			LockID:         "lock-1",
			LockValidUntil: "2099-01-01T00:00:00Z",
			LockJob:        "job-1",
			Status:         "in_progress",
			Phase:          "execution",
			HeadSHA:        "fedcba",
		}, nil)
		rec := serveLockRequest(router, http.MethodGet, lockTarget("25 Tasks/task.md"), "")
		Expect(rec.Code).To(Equal(http.StatusOK))
		var body map[string]interface{}
		Expect(json.Unmarshal(rec.Body.Bytes(), &body)).To(Succeed())
		Expect(body).To(HaveLen(6))
		Expect(body).To(HaveKeyWithValue("lock_id", "lock-1"))
		Expect(body).To(HaveKeyWithValue("lock_valid_until", "2099-01-01T00:00:00Z"))
		Expect(body).To(HaveKeyWithValue("lock_job", "job-1"))
		Expect(body).To(HaveKeyWithValue("status", "in_progress"))
		Expect(body).To(HaveKeyWithValue("phase", "execution"))
		Expect(body).To(HaveKeyWithValue("head_sha", "fedcba"))
	})
})
