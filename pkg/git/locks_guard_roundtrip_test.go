// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package git_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v3"

	"github.com/bborbe/git-rest/pkg/git"
)

// The round-trip specs run a file as git-rest writes it through the
// frontmatter writers that vault-api v0.96.1 (pkg/merge.go parseFile + render,
// yaml.Node based) and agent-task-controller v0.39.2 (pkg/result/result_writer.go,
// map[string]any + yaml.Marshal) really use, with a harmless phase change, and
// assert the guard accepts the result.

func roundTripSplit(content string) (header, body string) {
	rest := strings.TrimPrefix(content, "---\n")
	i := strings.Index(rest, "\n---")
	return rest[:i], strings.TrimPrefix(rest[i+len("\n---"):], "\n")
}

func roundTripLockedFile(validUntil string, quoted bool) string {
	v := validUntil
	if quoted {
		v = "\"" + validUntil + "\""
	}
	lock := "lock_cluster: \"nuke\"\n" +
		"lock_job: \"job-1\"\n" +
		"lock_id: \"lock-1\"\n" +
		"lock_valid_until: " + v + "\n" +
		"lock_keys: [\"task/a\", \"task/b\"]\n"
	return "---\ntitle: Task One\nstatus: in_progress\nphase: planning\n" + lock + "---\n# Task\n\nbody\n"
}

// vaultAPIWriter mirrors vault-api v0.96.1 pkg/merge.go parseFile + render.
func vaultAPIWriter(content string) (string, error) {
	header, body := roundTripSplit(content)
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(header), &document); err != nil {
		return "", err
	}
	mapping := document.Content[0]
	values := map[string]*yaml.Node{}
	var order []string
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i].Value
		if _, ok := values[key]; !ok {
			order = append(order, key)
		}
		values[key] = mapping.Content[i+1]
	}
	values["phase"] = &yaml.Node{Kind: yaml.ScalarNode, Value: "execution"}
	out := &yaml.Node{Kind: yaml.MappingNode}
	for _, key := range order {
		out.Content = append(out.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: key},
			values[key],
		)
	}
	encoded, err := yaml.Marshal(out)
	if err != nil {
		return "", err
	}
	return "---\n" + string(encoded) + "---\n" + body, nil
}

// controllerWriter mirrors agent-task-controller v0.39.2 result_writer.go.
func controllerWriter(content string) (string, error) {
	header, body := roundTripSplit(content)
	var fields map[string]any
	if err := yaml.Unmarshal([]byte(header), &fields); err != nil {
		return "", err
	}
	fields["phase"] = "execution"
	encoded, err := yaml.Marshal(map[string]any(fields))
	if err != nil {
		return "", err
	}
	return "---\n" + string(encoded) + "---\n" + body, nil
}

var _ = Describe("Lock guard round trip through the other frontmatter writers", func() {
	DescribeTable(
		"a file as git-rest writes it is accepted after the writer's harmless change",
		func(writer func(string) (string, error), validUntil string, quoted bool) {
			original := roundTripLockedFile(validUntil, quoted)
			transformed, err := writer(original)
			Expect(err).NotTo(HaveOccurred())
			Expect(git.LockGuardAcceptsForTest([]byte(transformed), []byte(original))).
				To(BeTrue(), "transformed:\n%s", transformed)
		},
		Entry("vault-api, quoted no fraction", vaultAPIWriter, "2099-01-01T00:00:00Z", true),
		Entry("vault-api, quoted fraction", vaultAPIWriter, "2099-01-01T00:00:00.123456Z", true),
		Entry(
			"vault-api, quoted fraction trailing zeros",
			vaultAPIWriter,
			"2099-01-01T00:00:00.120000Z",
			true,
		),
		Entry("vault-api, quoted offset +00:00", vaultAPIWriter, "2099-01-01T00:00:00+00:00", true),
		Entry("vault-api, quoted offset +01:00", vaultAPIWriter, "2099-01-01T01:00:00+01:00", true),
		Entry("vault-api, unquoted no fraction", vaultAPIWriter, "2099-01-01T00:00:00Z", false),
		Entry("vault-api, unquoted fraction", vaultAPIWriter, "2099-01-01T00:00:00.123456Z", false),
		Entry(
			"vault-api, unquoted offset +00:00",
			vaultAPIWriter,
			"2099-01-01T00:00:00+00:00",
			false,
		),
		Entry("controller, quoted no fraction", controllerWriter, "2099-01-01T00:00:00Z", true),
		Entry("controller, quoted fraction", controllerWriter, "2099-01-01T00:00:00.123456Z", true),
		Entry(
			"controller, quoted fraction trailing zeros",
			controllerWriter,
			"2099-01-01T00:00:00.120000Z",
			true,
		),
		Entry(
			"controller, quoted offset +00:00",
			controllerWriter,
			"2099-01-01T00:00:00+00:00",
			true,
		),
		Entry(
			"controller, quoted offset +01:00",
			controllerWriter,
			"2099-01-01T01:00:00+01:00",
			true,
		),
		Entry("controller, unquoted no fraction", controllerWriter, "2099-01-01T00:00:00Z", false),
		Entry(
			"controller, unquoted fraction",
			controllerWriter,
			"2099-01-01T00:00:00.123456Z",
			false,
		),
		Entry(
			"controller, unquoted offset +01:00",
			controllerWriter,
			"2099-01-01T01:00:00+01:00",
			false,
		),
	)

	It(
		"documents the unquoted cases the controller normalises (refused: the reader value changed)",
		func() {
			// git-rest always quotes lock scalars, so these can only come from a
			// hand or other-tool edit; when the controller rewrites the unquoted
			// timestamp in a different text, the guard refuses (fail closed).
			for _, validUntil := range []string{"2099-01-01T00:00:00.120000Z", "2099-01-01T00:00:00+00:00"} {
				original := roundTripLockedFile(validUntil, false)
				transformed, err := controllerWriter(original)
				Expect(err).NotTo(HaveOccurred())
				Expect(
					git.LockGuardAcceptsForTest([]byte(transformed), []byte(original)),
				).To(BeFalse())
			}
		},
	)
})
