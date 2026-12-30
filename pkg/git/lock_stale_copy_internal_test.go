// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git

import (
	"fmt"
	"testing"
	"time"
)

func TestStaleLockCopyCacheBoundsEntriesAndExpires(t *testing.T) {
	cache := newStaleLockCopyCache()
	base := time.Date(2026, 12, 30, 18, 0, 0, 0, time.UTC)
	for i := 0; i <= staleLockCopyMaxEntries; i++ {
		cache.remember(
			fmt.Sprintf("25 Tasks/task-%d.md", i),
			[]byte(fmt.Sprintf("content-%d", i)),
			base.Add(time.Duration(i)*time.Millisecond),
		)
	}
	if len(cache.entries) != staleLockCopyMaxEntries {
		t.Fatalf("expected %d entries, got %d", staleLockCopyMaxEntries, len(cache.entries))
	}
	if _, ok := cache.lookup("25 Tasks/task-0.md", base.Add(time.Second)); ok {
		t.Fatal("expected the earliest-expiring entry to be evicted")
	}
	got, ok := cache.lookup(
		fmt.Sprintf("25 Tasks/task-%d.md", staleLockCopyMaxEntries),
		base.Add(time.Second),
	)
	if !ok || string(got) != fmt.Sprintf("content-%d", staleLockCopyMaxEntries) {
		t.Fatalf("expected the newest entry kept, got %q ok=%v", got, ok)
	}
	expiredAt := base.Add(staleLockCopyTTL + time.Minute)
	if _, ok := cache.lookup("25 Tasks/task-1.md", expiredAt); ok {
		t.Fatal("expected an expired entry to be dropped")
	}
}
