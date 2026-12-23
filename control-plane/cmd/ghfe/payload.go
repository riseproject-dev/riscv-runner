// SPDX-License-Identifier: MIT

package main

import (
	"slices"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// senderDropKeys / repoDropKeys / repoOwnerDropKeys / orgDropKeys /
// jobDropKeys list the fields trimmed off workflow_job payloads before
// they hit installation_events. The lists are large but stable — drop only
// what's enumerated here, so future GitHub additions show up in the row by
// default. Invariant f264661.
var senderDropKeys = stringSet(
	"url", "html_url",
	"gists_url", "repos_url", "avatar_url", "events_url", "starred_url",
	"followers_url", "following_url", "organizations_url",
	"subscriptions_url", "received_events_url",
)

var repoDropKeys = stringSet(
	"url", "license",
	"git_url", "ssh_url", "svn_url", "html_url",
	"keys_url", "tags_url", "blobs_url", "clone_url", "forks_url",
	"hooks_url", "pulls_url", "teams_url", "trees_url", "events_url",
	"issues_url", "labels_url", "merges_url", "mirror_url", "archive_url",
	"commits_url", "compare_url", "branches_url", "comments_url",
	"contents_url", "git_refs_url", "git_tags_url", "releases_url",
	"statuses_url", "assignees_url", "downloads_url", "languages_url",
	"milestones_url", "stargazers_url", "deployments_url",
	"git_commits_url", "subscribers_url", "contributors_url",
	"issue_events_url", "subscription_url", "collaborators_url",
	"issue_comment_url", "notifications_url",
)

var repoOwnerDropKeys = senderDropKeys

var orgDropKeys = stringSet(
	"url",
	"hooks_url", "repos_url", "avatar_url", "events_url", "issues_url",
	"members_url", "public_members_url",
)

var jobDropKeys = stringSet(
	"url", "run_url", "check_run_url",
	"steps",
)

func stringSet(keys ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		m[k] = struct{}{}
	}
	return m
}

// trimWorkflowJobPayload returns a shallow-copy of payload with the noisy
// URL/license/steps fields removed. Preserves workflow_job.html_url.
func trimWorkflowJobPayload(payload map[string]any) map[string]any {
	out := shallowCopy(payload)
	if v, ok := out["sender"].(map[string]any); ok {
		out["sender"] = dropKeys(v, senderDropKeys)
	}
	if v, ok := out["repository"].(map[string]any); ok {
		repo := shallowCopy(v)
		if owner, ok := repo["owner"].(map[string]any); ok {
			repo["owner"] = dropKeys(owner, repoOwnerDropKeys)
		}
		out["repository"] = dropKeys(repo, repoDropKeys)
	}
	if v, ok := out["organization"].(map[string]any); ok {
		out["organization"] = dropKeys(v, orgDropKeys)
	}
	if v, ok := out["workflow_job"].(map[string]any); ok {
		out["workflow_job"] = dropKeys(v, jobDropKeys)
	}
	return out
}

// minimalJobPayload is the row body for drop paths (no matching label, banned
// entity). Those are the highest-volume rows, so keep identity only: enough to
// answer "which job, which repo, which labels" and nothing else.
func minimalJobPayload(job map[string]any, labels []string, repoFullName string) map[string]any {
	htmlURL, _ := job["html_url"].(string)
	return map[string]any{
		"workflow_job": map[string]any{
			"labels":   labels,
			"html_url": htmlURL,
		},
		"repository": map[string]any{"full_name": repoFullName},
	}
}

func shallowCopy(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func dropKeys(m map[string]any, drop map[string]struct{}) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if _, ok := drop[k]; !ok {
			out[k] = v
		}
	}
	return out
}

// matchLabelsToK8s maps a job's labels to (node selector, image). Returns
// ok=false with a zero selector when no rule matches; the caller emits
// IGNORED_NO_LABEL.
func matchLabelsToK8s(cfg internal.CIConfig, entityID int64, labels []string) (sel internal.NodeSelector, image string, ok bool) {
	for _, route := range internal.LabelRoutes(cfg) {
		if len(route.EntityIDs) > 0 && !slices.Contains(route.EntityIDs, entityID) {
			continue
		}
		if len(route.Labels) != len(labels) {
			continue
		}
		if slices.ContainsFunc(route.Labels, func(label string) bool {
			return !slices.Contains(labels, label)
		}) {
			continue
		}
		return route.Selector, route.Image, true
	}
	return internal.NodeSelector{}, "", false
}
