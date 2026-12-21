// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"context"
	stderrors "errors"
	"testing"

	"github.com/bborbe/errors"
)

func TestIsFetchRefTransactionConflict(t *testing.T) {
	const msg = "error: fetching ref refs/claim-mirror/task/x failed: incorrect old value provided"
	ctx := context.Background()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "raw git message",
			err:  stderrors.New(msg),
			want: true,
		},
		{
			name: "wrapped like runCmd",
			err:  errors.Wrapf(ctx, stderrors.New(msg), "git %v: %s", []string{"fetch"}, msg),
			want: true,
		},
		{
			name: "push rejection",
			err: stderrors.New(
				"! [remote rejected] refs/claim-mirror/task/x (incorrect old value provided)",
			),
			want: false,
		},
		{
			name: "unrelated fetch error",
			err:  stderrors.New("fatal: unable to access 'https://example.com/repo.git'"),
			want: false,
		},
		{
			name: "nil",
			err:  nil,
			want: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isFetchRefTransactionConflict(test.err); got != test.want {
				t.Fatalf(
					"isFetchRefTransactionConflict(%v) = %v, want %v",
					test.err,
					got,
					test.want,
				)
			}
		})
	}
}

func TestFetchWithRefConflictRetryRetriesOnConflict(t *testing.T) {
	ctx := context.Background()
	conflict := stderrors.New(
		"error: fetching ref refs/claim-mirror/task/x failed: incorrect old value provided",
	)
	attempts := 0
	err := fetchWithRefConflictRetry(ctx, func() error {
		attempts++
		if attempts < 3 {
			return conflict
		}
		return nil
	})
	if err != nil {
		t.Fatalf("fetchWithRefConflictRetry returned error: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}

func TestFetchWithRefConflictRetryStopsOnOtherError(t *testing.T) {
	ctx := context.Background()
	other := stderrors.New("fatal: unable to access 'https://example.com/repo.git'")
	attempts := 0
	err := fetchWithRefConflictRetry(ctx, func() error {
		attempts++
		return other
	})
	if !stderrors.Is(err, other) {
		t.Fatalf("err = %v, want %v", err, other)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}

	conflict := stderrors.New(
		"error: fetching ref refs/claim-mirror/task/x failed: incorrect old value provided",
	)
	attempts = 0
	err = fetchWithRefConflictRetry(ctx, func() error {
		attempts++
		return conflict
	})
	if !stderrors.Is(err, conflict) {
		t.Fatalf("err = %v, want %v", err, conflict)
	}
	if attempts != fetchRefConflictAttempts {
		t.Fatalf("attempts = %d, want %d", attempts, fetchRefConflictAttempts)
	}
}
