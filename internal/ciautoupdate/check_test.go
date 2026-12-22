package ciautoupdate

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"goodkind.io/go-makefile/selfupdate"
)

func TestSelectReleasesForBranchBuild(t *testing.T) {
	t.Parallel()
	releases := []githubRelease{
		{
			TagName:     "202608111500-13a-12345678",
			PublishedAt: time.Date(2026, time.August, 11, 15, 0, 0, 0, time.UTC),
		},
		{
			TagName:     "202608121600-13b-abcdef12",
			PublishedAt: time.Date(2026, time.August, 12, 16, 0, 0, 0, time.UTC),
		},
	}
	env := environment{
		commit:  "abcdef1234567890",
		refType: "branch",
		refName: "main",
	}

	selection, err := selectReleases(releases, env)
	if err != nil {
		t.Fatalf("selectReleases() error = %v", err)
	}

	if selection.target != releases[1].TagName || selection.previous != releases[0].TagName {
		t.Fatalf(
			"selection = %#v, want target %q and previous %q",
			selection,
			releases[1].TagName,
			releases[0].TagName,
		)
	}
}

func TestSelectReleasesForManualRunUsesLatestRelease(t *testing.T) {
	t.Parallel()
	releases := []githubRelease{
		{
			TagName:     "202608111500-13a-12345678",
			PublishedAt: time.Date(2026, time.August, 11, 15, 0, 0, 0, time.UTC),
		},
		{
			TagName:     "202608121600-13b-abcdef12",
			PublishedAt: time.Date(2026, time.August, 12, 16, 0, 0, 0, time.UTC),
		},
	}
	env := environment{
		commit:  "unreleased123456",
		refType: "branch",
		refName: "main",
		manual:  true,
	}

	selection, err := selectReleases(releases, env)
	if err != nil {
		t.Fatalf("selectReleases() error = %v", err)
	}

	if selection.target != releases[1].TagName || selection.previous != releases[0].TagName {
		t.Fatalf("selection = %#v, want latest two releases", selection)
	}
}

func TestLoadEnvironmentDetectsManualRun(t *testing.T) {
	t.Parallel()
	values := map[string]string{
		"GITHUB_REPOSITORY": "agoodkind/clyde",
		"GITHUB_SHA":        "abcdef1234567890",
		"GITHUB_REF_TYPE":   "branch",
		"GITHUB_REF_NAME":   "main",
		"GITHUB_EVENT_NAME": "workflow_dispatch",
		"GH_TOKEN":          "token",
	}

	env, err := loadEnvironment(func(name string) string { return values[name] })
	if err != nil {
		t.Fatalf("loadEnvironment() error = %v", err)
	}

	if !env.manual {
		t.Fatal("manual = false, want true")
	}
}

func TestSelectReleasesForStableTagSkipsDrafts(t *testing.T) {
	t.Parallel()
	releases := []githubRelease{
		{TagName: "draft", Draft: true},
		{TagName: "v1.4.2"},
		{TagName: "202608111500-13a-12345678"},
	}
	env := environment{
		commit:  "abcdef1234567890",
		refType: "tag",
		refName: "v1.4.2",
	}

	selection, err := selectReleases(releases, env)
	if err != nil {
		t.Fatalf("selectReleases() error = %v", err)
	}

	if selection.target != "v1.4.2" || selection.previous != releases[2].TagName {
		t.Fatalf("selection = %#v, want stable target and preceding release", selection)
	}
}

func TestConfirmedUpdateChecksInstalledVersionAndState(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, result, applied string
		want                  bool
	}{
		{"target", "applied", "target", true},
		{"binary and state disagree", "applied", "other", false},
		{"missing applied tag", "applied", "", false},
		{"update failed", "error", "target", false},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				state := selfupdate.State{LastResult: test.result, AppliedTag: test.applied}
				got, err := confirmedUpdate("target", "clyde version target", state, nil)
				if err != nil || got != test.want {
					t.Fatalf("confirmed = %t, error = %v, want %t", got, err, test.want)
				}
			},
		)
	}
}

func TestConfirmedUpdateAfterAnotherWorkflowPublishes(t *testing.T) {
	t.Parallel()

	const (
		first  = "202612222237-222-7b3974d6"
		second = "202612222238-223-b8149196"
		newer  = "202612222240-224-086cde41"
	)

	published := time.Date(2026, time.December, 22, 22, 46, 43, 0, time.UTC)
	fetch := func() ([]githubRelease, error) {
		return []githubRelease{
			{TagName: first, PublishedAt: published.Add(-time.Minute)},
			{TagName: second, PublishedAt: published},
			{TagName: newer, PublishedAt: published.Add(48 * time.Second)},
			{TagName: "draft", PublishedAt: published.Add(time.Minute), Draft: true},
		}, nil
	}

	for _, test := range []struct {
		target, applied string
		wantErr         error
	}{
		{first, newer, nil},
		{second, newer, nil},
		{second, first, errReleaseOrder},
		{second, "draft", errReleaseOrder},
		{second, "unknown", errReleaseOrder},
		{"missing", newer, errReleaseOrder},
	} {
		state := selfupdate.State{LastResult: "applied", AppliedTag: test.applied}
		got, err := confirmedUpdate(test.target, "clyde version "+test.applied, state, fetch)
		if got != (test.wantErr == nil) || !errors.Is(err, test.wantErr) {
			t.Errorf(
				"target %s, applied %s: confirmed = %t, error = %v",
				test.target,
				test.applied,
				got,
				err,
			)
		}
	}
}

func TestConfirmedUpdateReportsReleaseLookupFailure(t *testing.T) {
	t.Parallel()
	unavailable := errors.New("release lookup unavailable")
	state := selfupdate.State{LastResult: "applied", AppliedTag: "newer"}
	fetch := func() ([]githubRelease, error) {
		return nil, unavailable
	}
	ok, err := confirmedUpdate("target", "clyde version newer", state, fetch)
	if ok || !errors.Is(err, unavailable) {
		t.Fatalf("confirmed = %t, error = %v, want release lookup failure", ok, err)
	}
}

func TestBinaryVersionIgnoresStderr(t *testing.T) {
	directory := t.TempDir()
	sourcePath := filepath.Join(directory, "main.go")
	binaryPath := filepath.Join(directory, "version-helper")
	source := `package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stdout, "clyde version test-release")
	fmt.Fprintln(os.Stderr, "diagnostic")
}
`
	if err := os.WriteFile(sourcePath, []byte(source), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if output, err := commandOutput(
		t.Context(),
		directory,
		nil,
		"go",
		"build",
		"-o",
		binaryPath,
		sourcePath,
	); err != nil {
		t.Fatalf("go build error = %v, output = %q", err, output)
	}

	version, err := binaryVersion(t.Context(), directory, binaryPath)
	if err != nil {
		t.Fatalf("binaryVersion() error = %v", err)
	}

	if version != "clyde version test-release" {
		t.Fatalf("binaryVersion() = %q, want stdout only", version)
	}
}

func TestRemoveTestRootRejectsTempDirectory(t *testing.T) {
	t.Parallel()
	err := removeTestRoot(os.TempDir())
	if err == nil {
		t.Fatal("removeTestRoot() error = nil, want refusal")
	}
}

func TestRemoveTestRootRemovesOwnedDirectory(t *testing.T) {
	t.Parallel()
	root, err := os.MkdirTemp(testRootParent, testRootPattern)
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}

	if err := removeTestRoot(root); err != nil {
		t.Fatalf("removeTestRoot() error = %v", err)
	}

	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("Stat() error = %v, want not exist", err)
	}
}

func TestServiceManagerInvocation(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"/tmp/launchctl", "/tmp/systemctl"} {
		if !isServiceManagerInvocation(path) {
			t.Fatalf("isServiceManagerInvocation(%q) = false, want true", path)
		}
	}

	if isServiceManagerInvocation("/tmp/ci-auto-update") {
		t.Fatal("isServiceManagerInvocation(ci-auto-update) = true, want false")
	}
}
