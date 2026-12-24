// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/format"
)

//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6@v6.12.2 -generate

func TestSuite(t *testing.T) {
	time.Local = time.UTC
	format.TruncatedDiff = false
	RegisterFailHandler(Fail)
	suiteConfig, reporterConfig := GinkgoConfiguration()
	// The suite has grown to 275 real-git specs; at 300s it ran only 253 of them
	// on a loaded machine before the deadline (and 121 specs at 120s earlier).
	// 900s restores headroom without hiding a genuine hang; make test still
	// bounds the package at 20m.
	suiteConfig.Timeout = 900 * time.Second
	RunSpecs(t, "Git Test Suite", suiteConfig, reporterConfig)
}
