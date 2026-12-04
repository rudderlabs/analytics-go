package analytics

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublishedWorkflowExactVersionAndRetryIsolation(t *testing.T) {
	data, err := os.ReadFile(".github/workflows/published-sdk-e2e.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(data)
	for _, required := range []string{
		"types: [published]", "release_tag:", "module_version:",
		"needs: release-ref", "needs: retry-ref", "release-app-id: ${{ vars.RELEASE_APP_ID }}",
		"rudderlabs/github-action-sdk-e2e/.github/workflows/published-sdk-e2e.yml@",
		"package-version: ${{ needs.release-ref.outputs.version }}",
		"package-version: ${{ needs.retry-ref.outputs.version }}",
	} {
		if !strings.Contains(workflow, required) {
			t.Errorf("missing %q", required)
		}
	}
	parts := strings.SplitN(workflow, "\n  retry-ref:", 2)
	if len(parts) != 2 {
		t.Fatal("missing validation-only retry")
	}
	retry := strings.SplitN(parts[1], "\n  notify:", 2)[0]
	for _, forbidden := range []string{"slackapi/", "git push", "release-please", "id-token: write"} {
		if strings.Contains(retry, forbidden) {
			t.Errorf("retry contains %s", forbidden)
		}
	}
}

func TestReleaseEventTagGuard(t *testing.T) {
	requireWorkflowTools(t, "bash")
	data, err := os.ReadFile(".github/workflows/published-sdk-e2e.yml")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(string(data), "- name: Require the release event's exact stable tag", 2)
	if len(parts) != 2 {
		t.Fatal("missing release event tag guard")
	}
	script, err := yamlLiteralBlock(parts[1], "run: |")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, tag, ref string
		wantSuccess    bool
	}{
		{"canonical", "v5.0.0", "refs/tags/v5.0.0", true},
		{"wrong major", "v4.5.6", "refs/tags/v4.5.6", false},
		{"no leading v", "5.0.0", "refs/tags/5.0.0", false},
		{"mismatched ref", "v5.0.0", "refs/tags/v5.0.1", false},
		{"noncanonical", "v5.01.0", "refs/tags/v5.01.0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := t.TempDir() + "/output"
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "RELEASE_TAG="+tc.tag, "GITHUB_REF="+tc.ref, "GITHUB_OUTPUT="+output)
			_, err := cmd.CombinedOutput()
			if (err == nil) != tc.wantSuccess {
				t.Fatalf("tag guard success = %t, want %t", err == nil, tc.wantSuccess)
			}
			if tc.wantSuccess {
				contents, err := os.ReadFile(output)
				if err != nil || string(contents) != "version="+tc.tag+"\n" {
					t.Fatalf("version output = %q, error = %v", contents, err)
				}
			}
		})
	}
}

func TestRetryRequiresPublishedReleaseMetadata(t *testing.T) {
	requireWorkflowTools(t, "bash", "jq")
	data, err := os.ReadFile(".github/workflows/published-sdk-e2e.yml")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(string(data), "- name: Verify exact tag, version, and existing published release", 2)
	if len(parts) != 2 {
		t.Fatal("missing retry metadata check")
	}
	script, err := yamlLiteralBlock(parts[1], "run: |")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte("#!/bin/sh\nprintf '%s' \"$FAKE_RELEASE_JSON\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gh, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, tag, version, ref, metadata string
		wantSuccess                       bool
	}{
		{"published", "v5.0.0", "v5.0.0", "refs/tags/v5.0.0", `{"tag_name":"v5.0.0","draft":false,"prerelease":false,"published_at":"2026-10-28T12:00:00Z"}`, true},
		{"wrong version", "v5.0.0", "v5.0.1", "refs/tags/v5.0.0", `{"tag_name":"v5.0.0","draft":false,"prerelease":false,"published_at":"2026-10-28T12:00:00Z"}`, false},
		{"wrong ref", "v5.0.0", "v5.0.0", "refs/tags/v5.0.1", `{"tag_name":"v5.0.0","draft":false,"prerelease":false,"published_at":"2026-10-28T12:00:00Z"}`, false},
		{"metadata mismatch", "v5.0.0", "v5.0.0", "refs/tags/v5.0.0", `{"tag_name":"v5.0.1","draft":false,"prerelease":false,"published_at":"2026-10-28T12:00:00Z"}`, false},
		{"draft", "v5.0.0", "v5.0.0", "refs/tags/v5.0.0", `{"tag_name":"v5.0.0","draft":true,"prerelease":false,"published_at":null}`, false},
		{"prerelease", "v5.0.0", "v5.0.0", "refs/tags/v5.0.0", `{"tag_name":"v5.0.0","draft":false,"prerelease":true,"published_at":"2026-10-28T12:00:00Z"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "output")
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(),
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "GITHUB_REPOSITORY=rudderlabs/analytics-go",
				"RELEASE_TAG="+tc.tag, "MODULE_VERSION="+tc.version,
				"GITHUB_REF="+tc.ref, "FAKE_RELEASE_JSON="+tc.metadata,
				"GITHUB_OUTPUT="+output)
			_, err := cmd.CombinedOutput()
			if (err == nil) != tc.wantSuccess {
				t.Fatalf("retry metadata check success = %t, want %t", err == nil, tc.wantSuccess)
			}
			if tc.wantSuccess {
				contents, err := os.ReadFile(output)
				if err != nil || string(contents) != "version="+tc.version+"\n" {
					t.Fatalf("version output = %q, error = %v", contents, err)
				}
			}
		})
	}
}
