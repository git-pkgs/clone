package clone

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type originFixture struct {
	dir        string
	url        string
	firstSHA   string
	mainSHA    string
	featureSHA string
}

type submoduleOriginFixture struct {
	origin       originFixture
	submoduleDir string
}

func newOriginFixture(t *testing.T) originFixture {
	t.Helper()
	requireGit(t)

	dir := t.TempDir()
	runGitTest(t, dir, "init", "--quiet", "-b", "main")
	runGitTest(t, dir, "config", "uploadpack.allowAnySHA1InWant", "true")
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", "file.txt")
	runGitTest(t, dir, "commit", "--quiet", "-m", "first")
	firstSHA := runGitTest(t, dir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "commit", "--quiet", "-am", "main")
	mainSHA := runGitTest(t, dir, "rev-parse", "HEAD")
	runGitTest(t, dir, "tag", "v1", firstSHA)

	runGitTest(t, dir, "checkout", "--quiet", "-b", "feature")
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "commit", "--quiet", "-am", "feature")
	featureSHA := runGitTest(t, dir, "rev-parse", "HEAD")
	runGitTest(t, dir, "checkout", "--quiet", "main")

	url := "https://clone.test/repository"
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+dir+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", url)
	t.Setenv("GIT_CONFIG_KEY_1", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_1", "always")
	// remoteEnv defaults to https-only; the fixture routes through file://.
	t.Setenv("GIT_ALLOW_PROTOCOL", "https:file")

	return originFixture{
		dir:        dir,
		url:        url,
		firstSHA:   firstSHA,
		mainSHA:    mainSHA,
		featureSHA: featureSHA,
	}
}

func newSubmoduleOriginFixture(t *testing.T) submoduleOriginFixture {
	t.Helper()
	requireGit(t)

	submoduleDir := t.TempDir()
	runGitTest(t, submoduleDir, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(submoduleDir, "vendor.c"), []byte("first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, submoduleDir, "add", "vendor.c")
	runGitTest(t, submoduleDir, "commit", "--quiet", "-m", "first")

	origin := newOriginFixture(t)
	runGitTest(t, origin.dir, "submodule", "add", "--quiet", "file://"+submoduleDir, "vendor/library")
	runGitTest(t, origin.dir, "commit", "--quiet", "-m", "add submodule")
	origin.mainSHA = runGitTest(t, origin.dir, "rev-parse", "HEAD")

	return submoduleOriginFixture{origin: origin, submoduleDir: submoduleDir}
}

func (f submoduleOriginFixture) update(t *testing.T, content string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(f.submoduleDir, "vendor.c"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, f.submoduleDir, "commit", "--quiet", "-am", "update submodule")
	submoduleSHA := runGitTest(t, f.submoduleDir, "rev-parse", "HEAD")

	checkout := filepath.Join(f.origin.dir, "vendor", "library")
	runGitTest(t, checkout, "fetch", "--quiet", "origin", "main")
	runGitTest(t, checkout, "checkout", "--quiet", submoduleSHA)
	runGitTest(t, f.origin.dir, "add", "vendor/library")
	runGitTest(t, f.origin.dir, "commit", "--quiet", "-m", "update submodule pointer")
}

func TestEnsureClonesFetchesRefsAndUnshallows(t *testing.T) {
	origin := newOriginFixture(t)
	dst := filepath.Join(t.TempDir(), "nested", "checkout")
	ctx := context.Background()

	if err := Ensure(ctx, Retry{}, origin.url, dst, "", false); err != nil {
		t.Fatalf("initial Ensure: %v", err)
	}
	if got := Head(ctx, dst); got != origin.mainSHA {
		t.Fatalf("initial HEAD = %q, want %q", got, origin.mainSHA)
	}
	if got := runGitTest(t, dst, "rev-parse", "--is-shallow-repository"); got != "true" {
		t.Fatalf("initial checkout shallow = %q, want true", got)
	}

	if err := os.WriteFile(filepath.Join(origin.dir, "file.txt"), []byte("new main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, origin.dir, "commit", "--quiet", "-am", "new main")
	newMainSHA := runGitTest(t, origin.dir, "rev-parse", "HEAD")
	if err := Ensure(ctx, Retry{}, origin.url, dst, "", false); err != nil {
		t.Fatalf("update default branch: %v", err)
	}
	if got := Head(ctx, dst); got != newMainSHA {
		t.Errorf("updated HEAD = %q, want %q", got, newMainSHA)
	}

	cases := []struct {
		ref  string
		want string
	}{
		{"feature", origin.featureSHA},
		{"v1", origin.firstSHA},
		{origin.firstSHA, origin.firstSHA},
	}
	for _, test := range cases {
		if err := Ensure(ctx, Retry{}, origin.url, dst, test.ref, false); err != nil {
			t.Fatalf("Ensure ref %q: %v", test.ref, err)
		}
		if got := Head(ctx, dst); got != test.want {
			t.Errorf("HEAD after ref %q = %q, want %q", test.ref, got, test.want)
		}
	}

	if err := Ensure(ctx, Retry{}, origin.url, dst, "", true); err != nil {
		t.Fatalf("unshallow: %v", err)
	}
	if got := Head(ctx, dst); got != newMainSHA {
		t.Errorf("HEAD after unshallow = %q, want %q", got, newMainSHA)
	}
	if got := runGitTest(t, dst, "rev-parse", "--is-shallow-repository"); got != "false" {
		t.Errorf("checkout shallow after full Ensure = %q, want false", got)
	}
}

func TestEnsureWithOptionsInitializesAndUpdatesShallowSubmodules(t *testing.T) {
	fixture := newSubmoduleOriginFixture(t)
	dst := filepath.Join(t.TempDir(), "checkout")
	ctx := context.Background()
	contentPath := filepath.Join(dst, "vendor", "library", "vendor.c")

	if err := Ensure(ctx, Retry{}, fixture.origin.url, dst, "", false); err != nil {
		t.Fatalf("Ensure without submodules: %v", err)
	}
	if _, err := os.Stat(contentPath); !os.IsNotExist(err) {
		t.Fatalf("submodule content exists without opt-in: %v", err)
	}

	options := EnsureOptions{RecurseSubmodules: true}
	if err := EnsureWithOptions(ctx, Retry{}, fixture.origin.url, dst, "", options); err != nil {
		t.Fatalf("EnsureWithOptions: %v", err)
	}
	content, err := os.ReadFile(contentPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "first\n" {
		t.Errorf("submodule content = %q, want first revision", content)
	}
	submoduleCheckout := filepath.Join(dst, "vendor", "library")
	if got := runGitTest(t, submoduleCheckout, "rev-parse", "--is-shallow-repository"); got != "true" {
		t.Errorf("submodule shallow = %q, want true", got)
	}

	fixture.update(t, "updated\n")
	if err := EnsureWithOptions(ctx, Retry{}, fixture.origin.url, dst, "", options); err != nil {
		t.Fatalf("update checkout and submodule: %v", err)
	}
	content, err = os.ReadFile(contentPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "updated\n" {
		t.Errorf("updated submodule content = %q, want updated revision", content)
	}
}

// A hostile .gitmodules can name any https URL. The host's credential helper
// must not be asked to authenticate it, or private repositories the operator
// can read would be fetched into the untrusted checkout.
func TestEnsureWithOptionsDoesNotUseCredentialHelperForSubmodules(t *testing.T) {
	fixture, serverURL, marker, requests := newPrivateSubmoduleFixture(t)

	dst := filepath.Join(t.TempDir(), "checkout")
	var issues []SubmoduleIssue
	options := EnsureOptions{
		RecurseSubmodules: true,
		// A prefix that shares a string prefix but not a path segment.
		SubmoduleCredentialURLs: []string{serverURL + "/priv"},
		OnSubmoduleIssue:        func(issue SubmoduleIssue) { issues = append(issues, issue) },
	}
	if err := EnsureWithOptions(context.Background(), Retry{}, fixture.origin.url, dst, "", options); err != nil {
		t.Fatalf("EnsureWithOptions: %v", err)
	}
	if requests.Load() == 0 {
		t.Fatal("submodule update never contacted the private repository")
	}
	if calls, err := os.ReadFile(marker); err == nil {
		t.Errorf("credential helper was invoked for submodule URL: %q", calls)
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "file.txt")); err != nil {
		t.Errorf("parent checkout unusable after submodule failure: %v", err)
	}
	if len(issues) != 1 {
		t.Fatalf("issues = %+v, want one fetch failure", issues)
	}
	issue := issues[0]
	if issue.Path != "vendor/library" || issue.Reason != SubmoduleIssueFetchFailed ||
		issue.URL != serverURL+"/private.git" || issue.Output == "" {
		t.Errorf("issue = %+v", issue)
	}
}

func TestEnsureWithOptionsUsesCredentialHelperForTrustedSubmodules(t *testing.T) {
	fixture, serverURL, marker, _ := newPrivateSubmoduleFixture(t)

	dst := filepath.Join(t.TempDir(), "checkout")
	options := EnsureOptions{RecurseSubmodules: true, SubmoduleCredentialURLs: []string{serverURL + "/"}}
	if err := EnsureWithOptions(context.Background(), Retry{}, fixture.origin.url, dst, "", options); err != nil {
		t.Fatalf("EnsureWithOptions: %v", err)
	}
	calls, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("credential helper was not invoked for trusted submodule URL: %v", err)
	}
	if !strings.Contains(string(calls), "get") {
		t.Errorf("credential helper calls = %q, want get", calls)
	}
}

// newPrivateSubmoduleFixture points the fixture's submodule at a TLS server
// that always demands credentials, and installs a credential helper that
// records its invocations in marker.
func newPrivateSubmoduleFixture(t *testing.T) (submoduleOriginFixture, string, string, *atomic.Int32) {
	t.Helper()
	fixture := newSubmoduleOriginFixture(t)

	requests := &atomic.Int32{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("WWW-Authenticate", `Basic realm="private"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)

	origin := fixture.origin.dir
	runGitTest(t, origin, "config", "-f", ".gitmodules", "submodule.vendor/library.url", server.URL+"/private.git")
	runGitTest(t, origin, "commit", "--quiet", "-am", "point submodule at private repository")

	marker := filepath.Join(t.TempDir(), "helper-called")
	t.Setenv("CLONE_TEST_HELPER_MARKER", filepath.ToSlash(marker))
	t.Setenv("GIT_CONFIG_COUNT", "4")
	t.Setenv("GIT_CONFIG_KEY_2", "credential.helper")
	t.Setenv("GIT_CONFIG_VALUE_2", `!f() { echo "$1" >> "$CLONE_TEST_HELPER_MARKER"; }; f`)
	t.Setenv("GIT_CONFIG_KEY_3", "http.sslVerify")
	t.Setenv("GIT_CONFIG_VALUE_3", "false")
	return fixture, server.URL, marker, requests
}

const (
	fakeGitlink      = "0123456789abcdef0123456789abcdef01234567"
	fakeSubmoduleURL = "https://example.invalid/org/library.git"
)

// fakeSubmoduleUpdate runs EnsureWithOptions on an existing checkout with a
// runner that fails every submodule update with output, returning the update
// argv seen.
func fakeSubmoduleUpdate(t *testing.T, options EnsureOptions, output string) [][]string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "checkout")
	if err := os.MkdirAll(filepath.Join(dst, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	var updates [][]string
	retry := Retry{
		Attempts: 1,
		Run: func(_ context.Context, _ string, _ []string, args ...string) (string, error) {
			if out, ok := fakeSubmoduleListing(args); ok {
				return out, nil
			}
			if subcommand(args) == "submodule" && slices.Contains(args, "update") {
				updates = append(updates, append([]string(nil), args...))
				return output, errGitExit
			}
			return "", nil
		},
	}
	options.RecurseSubmodules = true
	if err := EnsureWithOptions(context.Background(), retry, "https://example.invalid/repo", dst, "", options); err != nil {
		t.Fatalf("EnsureWithOptions: %v", err)
	}
	return updates
}

func TestEnsureWithOptionsReportsSubmoduleFetchFailure(t *testing.T) {
	var issues []SubmoduleIssue
	options := EnsureOptions{OnSubmoduleIssue: func(issue SubmoduleIssue) { issues = append(issues, issue) }}
	fakeSubmoduleUpdate(t, options, "fatal: could not read from https://user:pa@ss@example.invalid/org/library.git\n")

	want := SubmoduleIssue{
		Path:   "vendor/library",
		URL:    fakeSubmoduleURL,
		Reason: SubmoduleIssueFetchFailed,
		Output: "fatal: could not read from https://REDACTED@example.invalid/org/library.git",
	}
	if !slices.Equal(issues, []SubmoduleIssue{want}) {
		t.Errorf("issues = %+v, want %+v", issues, want)
	}
}

func TestEnsureWithOptionsReturnsCancellationDuringIssueReport(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "checkout")
	if err := os.MkdirAll(filepath.Join(dst, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	retry := Retry{
		Attempts: 1,
		Run: func(_ context.Context, _ string, _ []string, args ...string) (string, error) {
			if subcommand(args) == "config" && slices.Contains(args, "--get") {
				cancel()
				return "", errGitExit
			}
			if out, ok := fakeSubmoduleListing(args); ok {
				return out, nil
			}
			if subcommand(args) == "submodule" && slices.Contains(args, "update") {
				return "fatal: not found", errGitExit
			}
			return "", nil
		},
	}
	options := EnsureOptions{RecurseSubmodules: true, OnSubmoduleIssue: func(SubmoduleIssue) {}}
	err := EnsureWithOptions(ctx, retry, "https://example.invalid/repo", dst, "", options)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

// Git registers the last name .gitmodules gives a path, so a check of the
// first name's URL would not cover the submodule Git fetches.
func TestEnsureWithOptionsWithholdsCredentialsForAmbiguousSubmodulePath(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "checkout")
	if err := os.MkdirAll(filepath.Join(dst, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	var updates [][]string
	retry := Retry{
		Attempts: 1,
		Run: func(_ context.Context, _ string, _ []string, args ...string) (string, error) {
			if subcommand(args) == "config" && slices.Contains(args, "--get-regexp") {
				return "submodule.a.path\nvendor/library\x00submodule.b.path\nvendor/library\x00", nil
			}
			if out, ok := fakeSubmoduleListing(args); ok {
				return out, nil
			}
			if subcommand(args) == "submodule" && slices.Contains(args, "update") {
				updates = append(updates, append([]string(nil), args...))
			}
			return "", nil
		},
	}
	options := EnsureOptions{RecurseSubmodules: true, SubmoduleCredentialURLs: []string{"https://example.invalid/org"}}
	if err := EnsureWithOptions(context.Background(), retry, "https://example.invalid/repo", dst, "", options); err != nil {
		t.Fatalf("EnsureWithOptions: %v", err)
	}
	if len(updates) != 1 || !slices.Contains(updates[0], "credential.helper=") {
		t.Errorf("updates = %q, want one with the credential helper disabled", updates)
	}
}

func TestEnsureWithOptionsSplitsSubmoduleUpdatesByCredentialURL(t *testing.T) {
	for _, test := range []struct {
		prefixes   []string
		wantHelper bool
	}{
		{nil, false},
		{[]string{"https://example.invalid/org"}, true},
		{[]string{"https://example.invalid/org/"}, true},
		{[]string{"https://EXAMPLE.invalid/org/library.git"}, true},
		{[]string{"https://example.invalid/or"}, false},
		{[]string{"https://example.invalid/other"}, false},
		{[]string{"https://example.invalid:8443/org"}, false},
	} {
		updates := fakeSubmoduleUpdate(t, EnsureOptions{SubmoduleCredentialURLs: test.prefixes}, "")
		if len(updates) != 1 {
			t.Fatalf("prefixes %q: updates = %q, want one", test.prefixes, updates)
		}
		disabled := slices.Contains(updates[0], "credential.helper=")
		if disabled == test.wantHelper {
			t.Errorf("prefixes %q: update args = %q, helper enabled want %v", test.prefixes, updates[0], test.wantHelper)
		}
	}
}

func TestEnsureWithOptionsRejectsInvalidCredentialURLs(t *testing.T) {
	for _, prefix := range []string{
		"http://example.invalid/org",
		"https://user:secret@example.invalid/org",
		"https://example.invalid/org?x=1",
		"https://example.invalid/org/../other",
		"https://example.invalid/org//other",
		"https://example.invalid/%2e%2e/other",
		"https://example.invalid/org%2Fother",
		"https://user:secret@example.invalid/%zz",
		"https://example.invalid/org?token=secret",
	} {
		ran := false
		retry := Retry{Run: func(context.Context, string, []string, ...string) (string, error) {
			ran = true
			return "", nil
		}}
		options := EnsureOptions{RecurseSubmodules: true, SubmoduleCredentialURLs: []string{prefix}}
		err := EnsureWithOptions(context.Background(), retry, "https://example.invalid/repo", t.TempDir(), "", options)
		if err == nil {
			t.Errorf("prefix %q accepted", prefix)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("error leaks credential: %v", err)
		}
		if ran {
			t.Errorf("prefix %q: Git ran before validation", prefix)
		}
		if ValidateSubmoduleCredentialURLs([]string{prefix}) == nil {
			t.Errorf("ValidateSubmoduleCredentialURLs accepted %q", prefix)
		}
	}
}

func TestCredentialAllowedRejectsAmbiguousSubmoduleURLs(t *testing.T) {
	prefixes, err := parseCredentialPrefixes([]string{"https://github.com/org"})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"https://github.com/org/../evil/repo",
		"https://github.com/org/%2e%2e/evil/repo",
		"https://github.com/org/%252e%252e/private",
		"https://github.com/org/repo%3Fother",
		"https://github.com/org//evil",
		"https://github.com/org-evil/repo",
		"https://user@github.com/org/repo",
		"https://github.com/org/repo?x",
		"https://github.com\\org/repo",
		"http://github.com/org/repo",
		"../org/repo",
		"",
	} {
		if credentialAllowed(prefixes, raw) {
			t.Errorf("credentialAllowed(%q) = true", raw)
		}
	}
	if !credentialAllowed(prefixes, "https://github.com/org/repo.git") {
		t.Error("credentialAllowed rejected a repository under the prefix")
	}
}

// fakeSubmoduleListing answers the local Git queries updateSubmodulesWithin
// makes before fetching, declaring one gitlink at vendor/library.
func fakeSubmoduleListing(args []string) (string, bool) {
	switch subcommand(args) {
	case "config":
		if slices.Contains(args, "--get") {
			return fakeSubmoduleURL + "\x00", true
		}
		return "submodule.library.path\nvendor/library\x00", true
	case "ls-tree":
		return "160000 commit " + fakeGitlink + "\tvendor/library\x00", true
	}
	return "", false
}

func TestEnsureWithOptionsIgnoresSubmoduleFailure(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "checkout")
	if err := os.MkdirAll(filepath.Join(dst, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	var syncArgs []string
	var syncEnv []string
	var updateArgs []string
	var updateEnv []string
	retry := Retry{
		Attempts: 1,
		Run: func(_ context.Context, dir string, env []string, args ...string) (string, error) {
			if out, ok := fakeSubmoduleListing(args); ok {
				return out, nil
			}
			switch subcommand(args) {
			case "fetch", "reset":
				return "", nil
			case "submodule":
				if dir != dst {
					t.Errorf("submodule dir = %q, want %q", dir, dst)
				}
				if slices.Contains(args, "sync") {
					syncArgs = append([]string(nil), args...)
					syncEnv = append([]string(nil), env...)
					return "", nil
				}
				updateArgs = append([]string(nil), args...)
				updateEnv = append([]string(nil), env...)
				return "fatal: repository not found", errGitExit
			default:
				return "", errors.New("unexpected Git command")
			}
		},
	}

	options := EnsureOptions{RecurseSubmodules: true}
	if err := EnsureWithOptions(
		context.Background(), retry, "https://example.invalid/repo", dst, "", options,
	); err != nil {
		t.Fatalf("EnsureWithOptions: %v", err)
	}
	wantSyncArgs := []string{
		"-c", "core.longpaths=true", "-c", "credential.helper=", "submodule", "sync", "--", "vendor/library",
	}
	if !slices.Equal(syncArgs, wantSyncArgs) {
		t.Errorf("submodule sync args = %v, want %v", syncArgs, wantSyncArgs)
	}
	wantUpdateArgs := []string{
		"-c", "core.longpaths=true", "-c", "credential.helper=",
		"submodule", "update", "--init", "--depth", "1", "--", "vendor/library",
	}
	if !slices.Equal(updateArgs, wantUpdateArgs) {
		t.Errorf("submodule update args = %v, want %v", updateArgs, wantUpdateArgs)
	}
	for name, env := range map[string][]string{"sync": syncEnv, "update": updateEnv} {
		if !slices.Contains(env, "GIT_PROTOCOL_FROM_USER=0") || !slices.Contains(env, "GIT_LITERAL_PATHSPECS=1") {
			t.Errorf("submodule %s env = %v", name, env)
		}
	}
}

func TestEnsureWithOptionsReturnsSubmoduleCancellation(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "checkout")
	if err := os.MkdirAll(filepath.Join(dst, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	retry := Retry{
		Attempts: 1,
		Run: func(_ context.Context, _ string, _ []string, args ...string) (string, error) {
			if out, ok := fakeSubmoduleListing(args); ok {
				return out, nil
			}
			if subcommand(args) == "submodule" {
				cancel()
				return "submodule canceled", errGitExit
			}
			return "", nil
		},
	}
	options := EnsureOptions{RecurseSubmodules: true}
	err := EnsureWithOptions(ctx, retry, "https://example.invalid/repo", dst, "", options)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if _, ok := errors.AsType[*UnreachableError](err); ok {
		t.Fatalf("cancellation wrapped as UnreachableError: %v", err)
	}
}

func TestEnsureRejectsInputBeforeRunningGit(t *testing.T) {
	for _, test := range []struct {
		url string
		ref string
	}{
		{"ssh://example.com/repo", "main"},
		{"https://example.com/repo", "--all"},
	} {
		calls := 0
		retry := Retry{
			Run: func(context.Context, string, []string, ...string) (string, error) {
				calls++
				return "", nil
			},
		}
		err := Ensure(context.Background(), retry, test.url, t.TempDir(), test.ref, false)
		if err == nil {
			t.Fatalf("Ensure(%q, %q) succeeded", test.url, test.ref)
		}
		if _, ok := errors.AsType[*UnreachableError](err); !ok {
			t.Fatalf("error %T = %v, want *UnreachableError", err, err)
		}
		if calls != 0 {
			t.Errorf("Git calls = %d, want 0", calls)
		}
	}
}

func TestEnsureReturnsContextErrorDirectly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	retry := Retry{
		Run: func(context.Context, string, []string, ...string) (string, error) {
			cancel()
			return "fatal: the remote end hung up unexpectedly", errGitExit
		},
	}
	err := Ensure(ctx, retry, "https://example.invalid/repo", filepath.Join(t.TempDir(), "dst"), "", false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if _, ok := errors.AsType[*UnreachableError](err); ok {
		t.Fatalf("cancellation wrapped as UnreachableError: %v", err)
	}
}

func TestEnsureRetriesCloneAndResetsPartialDestination(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "checkout")
	calls := 0
	var envs [][]string
	var argSets [][]string
	retry := Retry{
		Run: func(_ context.Context, _ string, env []string, args ...string) (string, error) {
			calls++
			envs = append(envs, append([]string(nil), env...))
			argSets = append(argSets, append([]string(nil), args...))
			if calls == 1 {
				if err := os.MkdirAll(dst, dirPerm); err != nil {
					return "", err
				}
				if err := os.WriteFile(filepath.Join(dst, "partial"), []byte("partial"), 0o644); err != nil {
					return "", err
				}
				return "fatal: expected flush after ref listing", errGitExit
			}
			return "", nil
		},
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	if err := Ensure(context.Background(), retry, "https://example.invalid/repo", dst, "", false); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if calls != 2 {
		t.Fatalf("clone calls = %d, want 2", calls)
	}
	if _, err := os.Stat(filepath.Join(dst, "partial")); !os.IsNotExist(err) {
		t.Errorf("partial clone remains: %v", err)
	}
	for i, env := range envs {
		if !slices.Contains(env, "GIT_PROTOCOL_FROM_USER=0") {
			t.Errorf("attempt %d env = %v", i+1, env)
		}
	}
	for i, args := range argSets {
		wantSuffix := []string{"--", "https://example.invalid/repo", dst}
		if len(args) < len(wantSuffix) || !slices.Equal(args[len(args)-len(wantSuffix):], wantSuffix) {
			t.Errorf("attempt %d args = %v", i+1, args)
		}
	}
}

func TestEnsureConfiguresLongPathsForCloneFetchAndReset(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "checkout")
	commands := make(map[string][]string)
	retry := Retry{
		Run: func(_ context.Context, _ string, _ []string, args ...string) (string, error) {
			commands[subcommand(args)] = append([]string(nil), args...)
			return "", nil
		},
	}

	err := Ensure(context.Background(), retry, "https://example.invalid/repo", dst, "main", false)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	for _, command := range []string{"clone", "fetch", "reset"} {
		args := commands[command]
		want := []string{"-c", "core.longpaths=true"}
		if len(args) < len(want) || !slices.Equal(args[:len(want)], want) {
			t.Errorf("%s args = %v, want prefix %v", command, args, want)
		}
	}
}

func TestEnsureMissingRefReturnsRefNotFoundError(t *testing.T) {
	for name, ref := range map[string]string{
		"branch":             "missing",
		"commit":             strings.Repeat("a", 40),
		"trailing path only": "release",
		"hex-only name":      "deadbeef",
	} {
		for _, existing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/existing checkout %t", name, existing), func(t *testing.T) {
				origin := newOriginFixture(t)
				runGitTest(t, origin.dir, "branch", "topic/release")
				dst := filepath.Join(t.TempDir(), "checkout")
				if existing {
					if err := Ensure(context.Background(), Retry{}, origin.url, dst, "", false); err != nil {
						t.Fatalf("Ensure: %v", err)
					}
				}
				err := Ensure(context.Background(), Retry{}, origin.url, dst, ref, false)
				assertRefNotFound(t, err, origin.url, ref)
			})
		}
	}
}

func TestEnsureCommitDeletedFromRemoteReturnsRefNotFoundError(t *testing.T) {
	origin := newOriginFixture(t)
	dst := filepath.Join(t.TempDir(), "checkout")
	if err := Ensure(context.Background(), Retry{}, origin.url, dst, origin.featureSHA, false); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	runGitTest(t, origin.dir, "branch", "--quiet", "-D", "feature")
	runGitTest(t, origin.dir, "reflog", "expire", "--expire=now", "--all")
	runGitTest(t, origin.dir, "gc", "--quiet", "--prune=now")
	// A plain fetch of a commit dst already holds never asks the remote, so
	// unshallowing is what sends the request.
	err := Ensure(context.Background(), Retry{}, origin.url, dst, origin.featureSHA, true)
	assertRefNotFound(t, err, origin.url, origin.featureSHA)
}

func TestEnsureProbesMissingRefOnce(t *testing.T) {
	dst := t.TempDir()
	if err := os.Mkdir(filepath.Join(dst, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	retry := Retry{
		Run: func(_ context.Context, _ string, _ []string, args ...string) (string, error) {
			calls[subcommand(args)]++
			return "fatal: unable to access 'https://example.invalid/repo/': could not resolve host: example.invalid", errors.New("exit status 128")
		},
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	err := Ensure(context.Background(), retry, "https://example.invalid/repo", dst, "main", false)
	if !errors.As(err, new(*UnreachableError)) {
		t.Fatalf("error %T = %v, want *UnreachableError", err, err)
	}
	if calls["fetch"] != DefaultAttempts || calls["ls-remote"] != 1 {
		t.Errorf("calls = %v, want %d fetch and 1 ls-remote", calls, DefaultAttempts)
	}
}

func TestEnsureReturnsCancellationDuringRefProbe(t *testing.T) {
	for name, probe := range map[string]struct {
		out string
		err error
	}{
		"probe fails":   {"", errGitExit},
		"probe answers": {"", nil},
	} {
		t.Run(name, func(t *testing.T) {
			dst := t.TempDir()
			if err := os.Mkdir(filepath.Join(dst, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			retry := Retry{
				Run: func(_ context.Context, _ string, _ []string, args ...string) (string, error) {
					if subcommand(args) == "ls-remote" {
						cancel()
						return probe.out, probe.err
					}
					return "fatal: couldn't find remote ref main", errGitExit
				},
			}
			err := Ensure(ctx, retry, "https://example.invalid/repo", dst, "main", false)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error %T = %v, want context.Canceled", err, err)
			}
			if errors.As(err, new(*UnreachableError)) || errors.As(err, new(*RefNotFoundError)) {
				t.Errorf("error %T = %v, want neither *UnreachableError nor *RefNotFoundError", err, err)
			}
		})
	}
}

func TestEnsureReturnsCancellationDuringReset(t *testing.T) {
	for _, ref := range []string{"", "main"} {
		t.Run("ref "+ref, func(t *testing.T) {
			dst := t.TempDir()
			if err := os.Mkdir(filepath.Join(dst, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			retry := Retry{
				Run: func(_ context.Context, _ string, _ []string, args ...string) (string, error) {
					if subcommand(args) == "reset" {
						cancel()
						return "", errors.New("signal: killed")
					}
					return "", nil
				},
			}
			err := Ensure(ctx, retry, "https://example.invalid/repo", dst, ref, false)
			if !errors.Is(err, context.Canceled) || errors.As(err, new(*UnreachableError)) {
				t.Errorf("error %T = %v, want context.Canceled", err, err)
			}
		})
	}
}

func assertRefNotFound(t *testing.T, err error, url, ref string) {
	t.Helper()
	var missing *RefNotFoundError
	if !errors.As(err, &missing) {
		t.Fatalf("error %T = %v, want *RefNotFoundError", err, err)
	}
	if missing.URL != url || missing.Ref != ref {
		t.Errorf("error = %+v, want URL %q and Ref %q", missing, url, ref)
	}
	if errors.As(err, new(*UnreachableError)) {
		t.Errorf("error %v is also an *UnreachableError", err)
	}
}

func TestEnsureFetchFailureWithRefPresentReturnsUnreachableError(t *testing.T) {
	for name, tc := range map[string]struct {
		ref    func(originFixture) string
		damage func(t *testing.T, origin originFixture, dst string)
	}{
		"remote gone": {
			ref: func(originFixture) string { return "main" },
			damage: func(t *testing.T, origin originFixture, _ string) {
				if err := os.RemoveAll(origin.dir); err != nil {
					t.Fatal(err)
				}
			},
		},
		"fetch fails locally for a commit the remote has": {
			ref: func(origin originFixture) string { return origin.firstSHA },
			damage: func(t *testing.T, _ originFixture, dst string) {
				if err := os.Mkdir(filepath.Join(dst, ".git", "FETCH_HEAD"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		"reset fails after fetching the commit": {
			ref: func(origin originFixture) string { return origin.firstSHA },
			damage: func(t *testing.T, _ originFixture, dst string) {
				if err := os.WriteFile(filepath.Join(dst, ".git", "index.lock"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			origin := newOriginFixture(t)
			dst := filepath.Join(t.TempDir(), "checkout")
			if err := Ensure(context.Background(), Retry{}, origin.url, dst, "", false); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			tc.damage(t, origin, dst)
			err := Ensure(context.Background(), Retry{}, origin.url, dst, tc.ref(origin), false)
			if !errors.As(err, new(*UnreachableError)) {
				t.Fatalf("error %T = %v, want *UnreachableError", err, err)
			}
			if errors.As(err, new(*RefNotFoundError)) {
				t.Errorf("error %v is also a *RefNotFoundError", err)
			}
		})
	}
}

func TestHeadReturnsEmptyOutsideRepository(t *testing.T) {
	if got := Head(context.Background(), t.TempDir()); got != "" {
		t.Errorf("Head = %q, want empty", got)
	}
}

// ensureWithoutSubmodules clones url into a fresh directory without touching
// its submodules, so a test can drive updateSubmodulesWithin directly.
func ensureWithoutSubmodules(t *testing.T, url string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "checkout")
	if err := Ensure(context.Background(), Retry{}, url, dst, "", false); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	return dst
}

// assertCheckedOut checks which files exist under dst, keyed by slash path.
func assertCheckedOut(t *testing.T, dst string, want map[string]bool) {
	t.Helper()
	for name, present := range want {
		_, err := os.Stat(filepath.Join(dst, filepath.FromSlash(name)))
		if present && err != nil {
			t.Errorf("%s missing: %v", name, err)
		}
		if !present && !os.IsNotExist(err) {
			t.Errorf("%s exists, want absent (err %v)", name, err)
		}
	}
}

func addTestSubmodule(t *testing.T, parentDir, url, submodulePath string) {
	t.Helper()
	runGitTest(t, parentDir, "submodule", "add", "--quiet", url, submodulePath)
	runGitTest(t, parentDir, "commit", "--quiet", "-m", "add "+submodulePath)
}

func TestUpdateSubmodulesWithinStopsAtDepthLimit(t *testing.T) {
	requireGit(t)

	// top -> a -> b -> c, each nested at "sub".
	top := newTestRepository(t, "top.txt")
	a := newTestRepository(t, "a.txt")
	b := newTestRepository(t, "b.txt")
	c := newTestRepository(t, "c.txt")
	const (
		topURL = "https://clone.test/top.git"
		aURL   = "https://clone.test/a.git"
		bURL   = "https://clone.test/b.git"
		cURL   = "https://clone.test/c.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, aURL: a.dir, bURL: b.dir, cURL: c.dir})
	addTestSubmodule(t, b.dir, cURL, "sub")
	addTestSubmodule(t, a.dir, bURL, "sub")
	addTestSubmodule(t, top.dir, aURL, "sub")

	for _, test := range []struct {
		maxDepth int
		want     map[string]bool
		issues   []string
	}{
		{1, map[string]bool{"sub/a.txt": true, "sub/sub/b.txt": false, "sub/sub/sub/c.txt": false},
			[]string{"sub/sub depth_limit " + bURL}},
		{2, map[string]bool{"sub/a.txt": true, "sub/sub/b.txt": true, "sub/sub/sub/c.txt": false},
			[]string{"sub/sub/sub depth_limit " + cURL}},
		{3, map[string]bool{"sub/a.txt": true, "sub/sub/b.txt": true, "sub/sub/sub/c.txt": true}, nil},
	} {
		dst := ensureWithoutSubmodules(t, topURL)
		var issues []string
		update := submoduleUpdate{
			budget:  submoduleBudget{maxDepth: test.maxDepth, maxModules: maxSubmodules},
			onIssue: collectIssues(&issues),
		}
		if err := updateSubmodulesWithin(context.Background(), Retry{}, dst, update); err != nil {
			t.Fatalf("maxDepth %d: %v", test.maxDepth, err)
		}
		assertCheckedOut(t, dst, test.want)
		if !slices.Equal(issues, test.issues) {
			t.Errorf("maxDepth %d issues = %q, want %q", test.maxDepth, issues, test.issues)
		}
	}
}

func collectIssues(issues *[]string) func(SubmoduleIssue) {
	return func(issue SubmoduleIssue) {
		*issues = append(*issues, issue.Path+" "+string(issue.Reason)+" "+issue.URL)
	}
}

func TestUpdateSubmodulesWithinStopsAtModuleLimit(t *testing.T) {
	requireGit(t)

	// top declares x and y; x declares z.
	top := newTestRepository(t, "top.txt")
	x := newTestRepository(t, "x.txt")
	y := newTestRepository(t, "y.txt")
	z := newTestRepository(t, "z.txt")
	const (
		topURL = "https://clone.test/top.git"
		xURL   = "https://clone.test/x.git"
		yURL   = "https://clone.test/y.git"
		zURL   = "https://clone.test/z.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, xURL: x.dir, yURL: y.dir, zURL: z.dir})
	addTestSubmodule(t, x.dir, zURL, "z")
	addTestSubmodule(t, top.dir, xURL, "x")
	addTestSubmodule(t, top.dir, yURL, "y")

	for _, test := range []struct {
		maxModules int
		want       map[string]bool
		issues     []string
	}{
		// A level that would exceed the budget is not fetched at all.
		{1, map[string]bool{"x/x.txt": false, "y/y.txt": false, "x/z/z.txt": false},
			[]string{"x module_limit " + xURL, "y module_limit " + yURL}},
		// Levels already fetched are kept when a later level would exceed it.
		{2, map[string]bool{"x/x.txt": true, "y/y.txt": true, "x/z/z.txt": false},
			[]string{"x/z module_limit " + zURL}},
		{3, map[string]bool{"x/x.txt": true, "y/y.txt": true, "x/z/z.txt": true}, nil},
	} {
		dst := ensureWithoutSubmodules(t, topURL)
		var issues []string
		update := submoduleUpdate{
			budget:  submoduleBudget{maxDepth: maxSubmoduleDepth, maxModules: test.maxModules},
			onIssue: collectIssues(&issues),
		}
		if err := updateSubmodulesWithin(context.Background(), Retry{}, dst, update); err != nil {
			t.Fatalf("maxModules %d: %v", test.maxModules, err)
		}
		assertCheckedOut(t, dst, test.want)
		if !slices.Equal(issues, test.issues) {
			t.Errorf("maxModules %d issues = %q, want %q", test.maxModules, issues, test.issues)
		}

		// Submodules a previous update checked out are not reported when a
		// later update stops at the budget.
		if test.maxModules == 3 {
			issues = nil
			update.budget.maxModules = 1
			if err := updateSubmodulesWithin(context.Background(), Retry{}, dst, update); err != nil {
				t.Fatalf("reused checkout: %v", err)
			}
			if len(issues) != 0 {
				t.Errorf("reused checkout issues = %q, want none", issues)
			}
		}
	}
}

func TestUpdateSubmodulesWithinSkipsCheckoutNotAtGitlink(t *testing.T) {
	requireGit(t)

	// top -> a -> b, each nested at "sub".
	top := newTestRepository(t, "top.txt")
	a := newTestRepository(t, "a.txt")
	b := newTestRepository(t, "b.txt")
	const (
		topURL = "https://clone.test/top.git"
		aURL   = "https://clone.test/a.git"
		bURL   = "https://clone.test/b.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, aURL: a.dir, bURL: b.dir})
	addTestSubmodule(t, a.dir, bURL, "sub")
	addTestSubmodule(t, top.dir, aURL, "sub")

	dst := filepath.Join(t.TempDir(), "checkout")
	ctx := context.Background()
	options := EnsureOptions{RecurseSubmodules: true}
	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
		t.Fatalf("first EnsureWithOptions: %v", err)
	}
	assertCheckedOut(t, dst, map[string]bool{"sub/a.txt": true, "sub/sub/b.txt": true})

	// Point top's gitlink at a commit a's remote does not have, so updating
	// the existing checkout of a fails and leaves it at its old HEAD.
	missing := "0123456789abcdef0123456789abcdef01234567"
	runGitTest(t, top.dir, "update-index", "--cacheinfo", "160000,"+missing+",sub")
	runGitTest(t, top.dir, "commit", "--quiet", "-m", "point sub at a missing commit")

	stale := pathFromGit(dst, "sub")
	var staleCommands [][]string
	retry := Retry{
		Attempts: 1,
		Run: func(ctx context.Context, dir string, env []string, args ...string) (string, error) {
			if dir == stale {
				staleCommands = append(staleCommands, args)
			}
			return Run(ctx, dir, env, args...)
		},
	}
	if err := EnsureWithOptions(ctx, retry, topURL, dst, "", options); err != nil {
		t.Fatalf("second EnsureWithOptions: %v", err)
	}
	for _, args := range staleCommands {
		if subcommand(args) != "rev-parse" {
			t.Errorf("walked into checkout not at its gitlink: git %v", args)
		}
	}
	if len(staleCommands) == 0 {
		t.Error("stale checkout HEAD was never compared with its gitlink")
	}
}

// assertEmptyDir checks that dir exists and holds nothing, as Git leaves an
// uninitialized submodule.
func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	if len(entries) != 0 {
		t.Errorf("%s holds %d entries, want none", dir, len(entries))
	}
}

func TestCachePrepareClearsSubmoduleThatFailsToUpdate(t *testing.T) {
	requireGit(t)

	top := newTestRepository(t, "top.txt")
	library := newTestRepository(t, "library.txt")
	const (
		topURL     = "https://clone.test/top.git"
		libraryURL = "https://clone.test/library.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, libraryURL: library.dir})
	addTestSubmodule(t, top.dir, libraryURL, "lib")

	var issues []string
	cache := Cache{Root: t.TempDir(), RecurseSubmodules: true, OnSubmoduleIssue: collectIssues(&issues)}
	dst := filepath.Join(t.TempDir(), "workspace", "src")
	ctx := context.Background()
	if _, err := cache.Prepare(ctx, topURL, "", dst); err != nil {
		t.Fatalf("first Prepare: %v", err)
	}
	assertCheckedOut(t, dst, map[string]bool{"lib/library.txt": true})

	missing := "0123456789abcdef0123456789abcdef01234567"
	runGitTest(t, top.dir, "update-index", "--cacheinfo", "160000,"+missing+",lib")
	runGitTest(t, top.dir, "commit", "--quiet", "-m", "point lib at a missing commit")

	if _, err := cache.Prepare(ctx, topURL, "", dst); err != nil {
		t.Fatalf("second Prepare: %v", err)
	}
	assertEmptyDir(t, filepath.Join(dst, "lib"))
	if want := []string{"lib fetch_failed " + libraryURL}; !slices.Equal(issues, want) {
		t.Errorf("issues = %q, want %q", issues, want)
	}
}

func TestEnsureWithOptionsRemovesDeletedSubmoduleCheckouts(t *testing.T) {
	requireGit(t)

	// top declares gone and sub; sub declares leaf.
	top := newTestRepository(t, "top.txt")
	gone := newTestRepository(t, "gone.txt")
	sub := newTestRepository(t, "sub.txt")
	leaf := newTestRepository(t, "leaf.txt")
	const (
		topURL  = "https://clone.test/top.git"
		goneURL = "https://clone.test/gone.git"
		subURL  = "https://clone.test/sub.git"
		leafURL = "https://clone.test/leaf.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, goneURL: gone.dir, subURL: sub.dir, leafURL: leaf.dir})
	addTestSubmodule(t, sub.dir, leafURL, "leaf")
	addTestSubmodule(t, top.dir, goneURL, "gone")
	addTestSubmodule(t, top.dir, subURL, "sub")

	dst := filepath.Join(t.TempDir(), "checkout")
	ctx := context.Background()
	options := EnsureOptions{RecurseSubmodules: true}
	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
		t.Fatalf("first EnsureWithOptions: %v", err)
	}
	assertCheckedOut(t, dst, map[string]bool{"gone/gone.txt": true, "sub/sub.txt": true, "sub/leaf/leaf.txt": true})

	runGitTest(t, sub.dir, "rm", "--quiet", "leaf")
	runGitTest(t, sub.dir, "commit", "--quiet", "-m", "remove leaf")
	runGitTest(t, top.dir, "rm", "--quiet", "gone")
	runGitTest(t, top.dir, "update-index", "--cacheinfo", "160000,"+runGitTest(t, sub.dir, "rev-parse", "HEAD")+",sub")
	runGitTest(t, top.dir, "commit", "--quiet", "-m", "remove gone, update sub")

	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
		t.Fatalf("second EnsureWithOptions: %v", err)
	}
	assertCheckedOut(t, dst, map[string]bool{"top.txt": true, "gone": false, "sub/sub.txt": true, "sub/leaf": false})
}

// fetchWithoutSubmodules moves dst to its origin's HEAD the way an update
// interrupted before the submodule step leaves it.
func fetchWithoutSubmodules(t *testing.T, dst string) {
	t.Helper()
	runGitTest(t, dst, "fetch", "--quiet", "origin", "HEAD")
	runGitTest(t, dst, "reset", "--quiet", "--hard", "--no-recurse-submodules", "FETCH_HEAD")
}

func TestEnsureWithOptionsRecoversFromInterruptedUpdate(t *testing.T) {
	requireGit(t)

	top := newTestRepository(t, "top.txt")
	gone := newTestRepository(t, "gone.txt")
	const (
		topURL  = "https://clone.test/top.git"
		goneURL = "https://clone.test/gone.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, goneURL: gone.dir})
	addTestSubmodule(t, top.dir, goneURL, "gone")

	dst := filepath.Join(t.TempDir(), "checkout")
	ctx := context.Background()
	options := EnsureOptions{RecurseSubmodules: true}
	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
		t.Fatalf("first EnsureWithOptions: %v", err)
	}
	runGitTest(t, top.dir, "rm", "--quiet", "gone")
	runGitTest(t, top.dir, "commit", "--quiet", "-m", "remove gone")
	fetchWithoutSubmodules(t, dst)

	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
		t.Fatalf("EnsureWithOptions: %v", err)
	}
	assertCheckedOut(t, dst, map[string]bool{"gone": false})
}

// The working tree of a recursive checkout is rebuilt on each update, so
// files added to it do not survive; a non-recursive update keeps them.
func TestEnsureWithOptionsRebuildsWorktreeOnlyWhenRecursive(t *testing.T) {
	topURL, dst := newLibraryCheckout(t)
	ctx := context.Background()
	for _, recurse := range []bool{false, true} {
		if err := os.WriteFile(filepath.Join(dst, "local.txt"), []byte("local\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", EnsureOptions{RecurseSubmodules: recurse}); err != nil {
			t.Fatalf("recurse %v: EnsureWithOptions: %v", recurse, err)
		}
		assertCheckedOut(t, dst, map[string]bool{"local.txt": !recurse, "top.txt": true, "lib/library.txt": true})
	}
}

func TestEnsureCleansSubmoduleReplacedByTrackedDirectory(t *testing.T) {
	requireGit(t)

	top := newTestRepository(t, "top.txt")
	library := newTestRepository(t, "old.c")
	const (
		topURL     = "https://clone.test/top.git"
		libraryURL = "https://clone.test/library.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, libraryURL: library.dir})
	addTestSubmodule(t, top.dir, libraryURL, "lib")

	dst := filepath.Join(t.TempDir(), "checkout")
	ctx := context.Background()
	options := EnsureOptions{RecurseSubmodules: true}
	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
		t.Fatalf("first EnsureWithOptions: %v", err)
	}

	runGitTest(t, top.dir, "rm", "--quiet", "lib")
	if err := os.MkdirAll(filepath.Join(top.dir, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(top.dir, "lib", "new.c"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, top.dir, "add", "lib/new.c")
	runGitTest(t, top.dir, "commit", "--quiet", "-m", "vendor lib as files")

	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
		t.Fatalf("second EnsureWithOptions: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(dst, "lib"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, []string{"new.c"}) {
		t.Errorf("lib holds %q, want only new.c", names)
	}
}

// A path that was a gitlink can sit under a symlink in a later commit. The
// cleanup must not follow it, here into .git.
func TestEnsureDoesNotRemoveThroughSymlinkedParent(t *testing.T) {
	requireGit(t)

	for _, recurse := range []bool{false, true} {
		top := newTestRepository(t, "top.txt")
		sub := newTestRepository(t, "sub.txt")
		const (
			topURL = "https://clone.test/top.git"
			subURL = "https://clone.test/sub.git"
		)
		configureTestURLs(t, map[string]string{topURL: top.dir, subURL: sub.dir})
		runGitTest(t, top.dir, "config", "-f", ".gitmodules", "submodule.objects.path", "alias/objects")
		runGitTest(t, top.dir, "config", "-f", ".gitmodules", "submodule.objects.url", subURL)
		runGitTest(t, top.dir, "add", ".gitmodules")
		runGitTest(t, top.dir, "update-index", "--add", "--cacheinfo", "160000,"+sub.commit+",alias/objects")
		runGitTest(t, top.dir, "commit", "--quiet", "-m", "gitlink under alias")

		dst := filepath.Join(t.TempDir(), "checkout")
		ctx := context.Background()
		options := EnsureOptions{RecurseSubmodules: recurse}
		if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
			t.Fatalf("recurse %v: first EnsureWithOptions: %v", recurse, err)
		}
		runGitTest(t, top.dir, "rm", "--quiet", "--cached", "alias/objects")
		if err := os.Symlink(".git", filepath.Join(top.dir, "alias")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		runGitTest(t, top.dir, "add", "alias")
		runGitTest(t, top.dir, "commit", "--quiet", "-m", "alias is a symlink")

		_ = EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options)
		if _, err := os.Stat(filepath.Join(dst, ".git", "objects")); err != nil {
			t.Errorf("recurse %v: .git/objects after update: %v", recurse, err)
		}
	}
}

// An update canceled after a submodule moved but before its own submodules
// did leaves a stale nested checkout under one at its gitlink.
func TestEnsureWithOptionsRecoversInterruptedNestedUpdate(t *testing.T) {
	requireGit(t)

	top := newTestRepository(t, "top.txt")
	sub := newTestRepository(t, "sub.txt")
	leaf := newTestRepository(t, "leaf.txt")
	const (
		topURL  = "https://clone.test/top.git"
		subURL  = "https://clone.test/sub.git"
		leafURL = "https://clone.test/leaf.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, subURL: sub.dir, leafURL: leaf.dir})
	addTestSubmodule(t, sub.dir, leafURL, "leaf")
	addTestSubmodule(t, top.dir, subURL, "sub")

	dst := filepath.Join(t.TempDir(), "checkout")
	ctx := context.Background()
	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", EnsureOptions{RecurseSubmodules: true}); err != nil {
		t.Fatalf("EnsureWithOptions: %v", err)
	}

	if err := os.WriteFile(filepath.Join(leaf.dir, "leaf.txt"), []byte("leaf2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, leaf.dir, "commit", "--quiet", "-am", "leaf2")
	runGitTest(t, sub.dir, "update-index", "--cacheinfo", "160000,"+runGitTest(t, leaf.dir, "rev-parse", "HEAD")+",leaf")
	runGitTest(t, sub.dir, "commit", "--quiet", "-m", "update leaf")
	runGitTest(t, top.dir, "update-index", "--cacheinfo", "160000,"+runGitTest(t, sub.dir, "rev-parse", "HEAD")+",sub")
	runGitTest(t, top.dir, "commit", "--quiet", "-m", "update sub")
	fetchWithoutSubmodules(t, dst)
	fetchWithoutSubmodules(t, filepath.Join(dst, "sub"))

	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", EnsureOptions{RecurseSubmodules: true}); err != nil {
		t.Fatalf("second EnsureWithOptions: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(dst, "sub", "leaf", "leaf.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "leaf2\n" {
		t.Errorf("nested submodule content = %q, want leaf2", content)
	}
}

func TestEnsureClearsMovedSubmodulePath(t *testing.T) {
	requireGit(t)

	top := newTestRepository(t, "top.txt")
	library := newTestRepository(t, "library.txt")
	const (
		topURL     = "https://clone.test/top.git"
		libraryURL = "https://clone.test/library.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, libraryURL: library.dir})
	addTestSubmodule(t, top.dir, libraryURL, "old")

	dst := filepath.Join(t.TempDir(), "checkout")
	ctx := context.Background()
	options := EnsureOptions{RecurseSubmodules: true}
	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
		t.Fatalf("first EnsureWithOptions: %v", err)
	}
	runGitTest(t, top.dir, "mv", "old", "new")
	runGitTest(t, top.dir, "commit", "--quiet", "-m", "move library")

	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
		t.Fatalf("second EnsureWithOptions: %v", err)
	}
	assertCheckedOut(t, dst, map[string]bool{"old": false, "new/library.txt": true})
}

// newLibraryCheckout returns a checkout of a repository with a submodule at
// lib, fetched recursively.
func newLibraryCheckout(t *testing.T) (string, string) {
	t.Helper()
	requireGit(t)
	top := newTestRepository(t, "top.txt")
	library := newTestRepository(t, "library.txt")
	const (
		topURL     = "https://clone.test/top.git"
		libraryURL = "https://clone.test/library.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, libraryURL: library.dir})
	addTestSubmodule(t, top.dir, libraryURL, "lib")
	dst := filepath.Join(t.TempDir(), "checkout")
	if err := EnsureWithOptions(context.Background(), Retry{}, topURL, dst, "", EnsureOptions{RecurseSubmodules: true}); err != nil {
		t.Fatalf("EnsureWithOptions: %v", err)
	}
	return topURL, dst
}

// A submodule URL can name an empty repository, which leaves a checkout with
// an unborn HEAD. That is a missing submodule, not a reason to fail.
func TestEnsureTreatsEmptySubmoduleRepositoryAsMissing(t *testing.T) {
	requireGit(t)

	top := newTestRepository(t, "top.txt")
	empty := t.TempDir()
	runGitTest(t, empty, "init", "--quiet", "-b", "main")
	const (
		topURL   = "https://clone.test/top.git"
		emptyURL = "https://clone.test/empty.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, emptyURL: empty})
	runGitTest(t, top.dir, "config", "-f", ".gitmodules", "submodule.lib.path", "lib")
	runGitTest(t, top.dir, "config", "-f", ".gitmodules", "submodule.lib.url", emptyURL)
	runGitTest(t, top.dir, "add", ".gitmodules")
	runGitTest(t, top.dir, "update-index", "--add", "--cacheinfo", "160000,"+top.commit+",lib")
	runGitTest(t, top.dir, "commit", "--quiet", "-m", "submodule from an empty repository")

	var issues []string
	options := EnsureOptions{RecurseSubmodules: true, OnSubmoduleIssue: collectIssues(&issues)}
	dst := filepath.Join(t.TempDir(), "checkout")
	for range 2 {
		issues = nil
		if err := EnsureWithOptions(context.Background(), Retry{}, topURL, dst, "", options); err != nil {
			t.Fatalf("EnsureWithOptions: %v", err)
		}
		assertEmptyDir(t, filepath.Join(dst, "lib"))
		if want := []string{"lib fetch_failed " + emptyURL}; !slices.Equal(issues, want) {
			t.Errorf("issues = %q, want %q", issues, want)
		}
	}
}

func TestEnsureWithOptionsRecoversFromBrokenSubmoduleGitfile(t *testing.T) {
	for _, target := range []string{"missing", "no-head"} {
		topURL, dst := newLibraryCheckout(t)
		lib := filepath.Join(dst, "lib")
		gitDir := filepath.Join(dst, ".git", "broken-"+target)
		if target == "no-head" {
			if err := os.MkdirAll(gitDir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(lib, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := EnsureWithOptions(context.Background(), Retry{}, topURL, dst, "", EnsureOptions{RecurseSubmodules: true}); err != nil {
			t.Fatalf("%s: EnsureWithOptions: %v", target, err)
		}
		assertCheckedOut(t, dst, map[string]bool{"lib/library.txt": true})
	}
}

// addTestGitConfig appends key=value to the GIT_CONFIG_* entries a test set.
func addTestGitConfig(t *testing.T, key, value string) {
	t.Helper()
	count, err := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	if err != nil {
		count = 0
	}
	t.Setenv(fmt.Sprintf("GIT_CONFIG_KEY_%d", count), key)
	t.Setenv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", count), value)
	t.Setenv("GIT_CONFIG_COUNT", fmt.Sprint(count+1))
}

// With extensions.submodulePathConfig, a submodule named with a slash keeps
// its repository at an encoded location. The reused repository must still be
// pointed at the new URL, or update fetches from the old one.
func TestEnsureWithOptionsSyncsURLWithSubmodulePathConfig(t *testing.T) {
	requireGit(t)

	first := newTestRepository(t, "first.txt")
	second := newTestRepository(t, "second.txt")
	top := newTestRepository(t, "top.txt")
	const (
		topURL    = "https://clone.test/top.git"
		firstURL  = "https://clone.test/first.git"
		secondURL = "https://clone.test/second.git"
	)
	configureTestURLs(t, map[string]string{topURL: top.dir, firstURL: first.dir, secondURL: second.dir})
	addTestGitConfig(t, "init.defaultSubmodulePathConfig", "true")
	runGitTest(t, top.dir, "submodule", "add", "--quiet", "--name", "vendor/dependency", firstURL, "deps/library")
	runGitTest(t, top.dir, "commit", "--quiet", "-am", "add submodule")

	dst := filepath.Join(t.TempDir(), "checkout")
	ctx := context.Background()
	options := EnsureOptions{RecurseSubmodules: true}
	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
		t.Fatalf("first EnsureWithOptions: %v", err)
	}
	if got := runGitTest(t, dst, "config", "--get", "extensions.submodulePathConfig"); got != "true" {
		t.Skipf("Git does not support extensions.submodulePathConfig (got %q)", got)
	}

	runGitTest(t, top.dir, "config", "--file", ".gitmodules", "submodule.vendor/dependency.url", secondURL)
	runGitTest(t, top.dir, "add", ".gitmodules")
	runGitTest(t, top.dir, "update-index", "--cacheinfo", "160000,"+second.commit+",deps/library")
	runGitTest(t, top.dir, "commit", "--quiet", "-m", "retarget submodule")

	if err := EnsureWithOptions(ctx, Retry{}, topURL, dst, "", options); err != nil {
		t.Fatalf("second EnsureWithOptions: %v", err)
	}
	assertCheckedOut(t, dst, map[string]bool{"deps/library/second.txt": true})
}
