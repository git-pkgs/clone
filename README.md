# clone

Go library for programs that keep local checkouts of HTTPS Git repositories. Clone, fetch, remote queries, command retries, and blob reads shell out to the `git` binary, which must be on `PATH`. Programs that read many blobs can use the optional `gogit` module for in-process object access. Both modules support Go 1.25 or later.

## Install

```
go get github.com/git-pkgs/clone
```

## Clone or update a checkout

`Ensure` creates a shallow clone on its first call, then fetches and resets the existing checkout on later calls. The ref can be a branch, tag, commit ID, or an empty string for the remote's default branch.

```go
ctx := context.Background()
url := "https://github.com/git-pkgs/clone"
dst := "/var/cache/my-tool/clone"

if err := clone.Ensure(ctx, clone.Retry{}, url, dst, "main", false); err != nil {
    log.Fatal(err)
}

fmt.Println(clone.Head(ctx, dst))
```

Pass `true` as the final argument for a full clone, including when an existing shallow checkout needs to be unshallowed. Clone and fetch errors are returned as `*clone.UnreachableError`, except when the context was canceled or reached its deadline. When the remote answers but does not advertise the requested ref, the error is a `*clone.RefNotFoundError` instead, and a full commit ID counts as missing when the remote refuses the fetch with `not our ref` or `unadvertised object`. `errors.As` retrieves the URL and underlying Git error. `ValidateURL` accepts `https://` URLs, while `ValidateRef` rejects leading hyphens, `..`, and characters outside letters, digits, `.`, `_`, `/`, and `-`.

Use `EnsureWithOptions` to include submodules. Submodules are initialized and updated recursively with depth 1 after both a new clone and an existing checkout update. This step is best-effort because submodules may be large or refer to unavailable URLs; failures leave the parent checkout usable. Context cancellation is still returned. Recursion is bounded: submodules are fetched one nesting level at a time, at most 8 levels deep and 256 submodules in total. When fetching a repository's submodules would exceed either limit, the submodule step stops before fetching them; submodules already fetched are kept and `Submodules` reports the rest as unavailable. With `RecurseSubmodules`, updating an existing checkout first removes everything in it except `.git`, then resets and checks submodules out again from their repositories under `.git/modules`, fetching only commits those lack. No submodule keeps files from an earlier commit, including after a failed or canceled update, and any other files added to the working tree are discarded. A submodule that could not be fetched is left empty, as an uninitialized submodule appears. Submodule URLs come from the cloned repository's `.gitmodules`, so submodules are fetched with the ambient credential helper disabled. Other ambient Git credentials are not disabled: an unscoped `http.extraHeader`, `GIT_ASKPASS` or `core.askPass` can still authenticate a repository-chosen submodule URL. Callers that fetch untrusted repositories with `RecurseSubmodules` should scope those credentials to trusted URLs or remove them.

To fetch private submodules, list trusted URL prefixes in `SubmoduleCredentialURLs`. A submodule whose resolved URL is under one of them is fetched with the ambient credential helper; prefixes match on path segment boundaries, so `https://github.com/my-org` covers `https://github.com/my-org/lib.git` but not `https://github.com/my-org-two/lib.git`. Any repository can name a trusted URL in its `.gitmodules`, so every repository the helper can read under those prefixes may end up in a checkout of an untrusted repository. Prefixes must be `https://` with no userinfo, query, fragment or dot segments; `ValidateSubmoduleCredentialURLs` checks a list up front. The prefix is matched against the URL in `.gitmodules`, before Git applies `url.<base>.insteadOf`, so the caller's own rewrites of a trusted prefix also receive credentials.

Set `OnSubmoduleIssue` to learn which submodules are missing. It is called once per submodule with its path relative to `dst`, its credential-free URL, a reason (`SubmoduleIssueFetchFailed`, `SubmoduleIssueDepthLimit` or `SubmoduleIssueModuleLimit`) and, for a failed fetch, Git's output with URL userinfo redacted. Submodules nested beneath a skipped one are not reported.

```go
err := clone.EnsureWithOptions(ctx, clone.Retry{}, url, dst, "main",
    clone.EnsureOptions{
        RecurseSubmodules:       true,
        SubmoduleCredentialURLs: []string{"https://github.com/my-org"},
        OnSubmoduleIssue: func(issue clone.SubmoduleIssue) {
            log.Printf("submodule %s %s: %s", issue.Path, issue.Reason, issue.Output)
        },
    },
)
if err != nil {
    log.Fatal(err)
}
```

## Temporarily check out an exact tag

`CheckoutTag` resolves only a local tag with the given exact name, peels an
annotated tag to its commit, and checks it out with detached HEAD. The returned
function restores the previous commit and reattaches its branch if that branch
has not moved. Both operations discard tracked changes.

```go
restore, err := clone.CheckoutTag(ctx, dst, "v1.2.3")
if err != nil {
    log.Fatal(err)
}
defer func() {
    if err := restore(context.Background()); err != nil {
        log.Printf("restore checkout: %v", err)
    }
}()
```

Use `errors.Is(err, clone.ErrTagNotFound)` to distinguish an absent tag from
an invalid tag or another local repository error. `CheckoutTag` does not fetch.

## Persistent cache

`Cache` stores one checkout per URL under `Root`. `Prepare` holds a per-URL lock while updating the shallow checkout, then replaces `dst` with a copy and returns its commit. The destination must be outside `Root`. Set `RecurseSubmodules` to copy best-effort shallow submodule checkouts into each destination; `SubmoduleCredentialURLs` and `OnSubmoduleIssue` behave as in `EnsureOptions`.

```go
cache := clone.Cache{
    Root:              "/var/cache/my-tool/repositories",
    RecurseSubmodules: true,
}

commit, err := cache.Prepare(ctx,
    "https://github.com/git-pkgs/clone",
    "",
    "/tmp/job/src",
)
if err != nil {
    log.Fatal(err)
}

fmt.Println(commit, cache.DiskBytes("https://github.com/git-pkgs/clone"))
```

Call `Submodules` on the prepared checkout to read pinned identities without changing `Prepare`'s return values. Declared submodules that could not be fetched are included with `Initialized` set to false, `Status` set to `SubmoduleStatusUnavailable`, and a credential-free error string.

```go
submodules, err := clone.Submodules(ctx, "/tmp/job/src")
if err != nil {
    log.Fatal(err)
}
for _, submodule := range submodules {
    fmt.Println(submodule.Path, submodule.PURL, submodule.Status)
}
```

When a historical commit is missing from the shallow cache, `EnsureCommit` unshallows the checkout:

```go
if err := cache.EnsureCommit(ctx, url, commit); err != nil {
    log.Fatal(err)
}
```

## Read a file from a commit

`clone.InspectBlob` runs `git show` and returns at most `maxBytes`. The optional `github.com/git-pkgs/clone/gogit` module reads the object in process and falls back to `git show` for unsupported object formats and repository layouts. Install it separately when repeated process startup is costly:

```
go get github.com/git-pkgs/clone/gogit
```

Both implementations use the object's size to distinguish content exactly at the limit from truncated content. Complete reads use `magic.Detect`; truncated reads use `magic.DetectPrefix` so the result can report that later bytes may change the classification. They retain returned content for text, binary, and unknown results, and validate commits and paths before reading the repository. `ValidCommit` and `SanitizePath` are also available when callers need to validate input earlier:

```go
path, ok := clone.SanitizePath("cmd/tool/main.go")
if !ok || !clone.ValidCommit(commit) {
    log.Fatal("invalid commit or path")
}

result, err := gogit.InspectBlob(
    ctx,
    filepath.Join(cache.Dir(url), "src"),
    commit,
    path,
    2<<20,
)
if err != nil {
    log.Fatal(err)
}
if result.Detection.Kind == magic.KindText &&
    result.Detection.Encoding == "utf-8" {
    fmt.Printf("%s", result.Content)
}
fmt.Println("truncated:", result.Truncated)
```

`clone.Blob` and `gogit.Blob` are available for callers that only need the original NUL-based binary flag. They return nil content when a NUL occurs within the returned range; a NUL beyond `maxBytes` is not observed.

## Remote queries

`RemoteBranches` returns sorted branch names from `git ls-remote --heads`. It disables terminal prompts and the ambient credential helper so a supplied URL cannot trigger credential lookup. `RemoteHead` returns the SHA advertised for `HEAD` and keeps ambient non-interactive credentials available.

```go
branches, err := clone.RemoteBranches(ctx, clone.Retry{}, url)
if err != nil {
    log.Fatal(err)
}

head, err := clone.RemoteHead(ctx, clone.Retry{}, url)
if err != nil {
    log.Fatal(err)
}
```

## Retry policy

The zero value of `Retry` allows three attempts with exponential backoff and positive jitter. `Do` retries only recognized network and remote-service failures. Permanent markers win when output contains both kinds, and an unknown message stops after the first attempt.

```go
retry := clone.Retry{
    Notify: func(notice clone.Notice) {
        log.Printf(
            "retrying %s after attempt %d of %d in %s",
            notice.Label,
            notice.Attempt,
            notice.Attempts,
            notice.Delay,
        )
    },
}

out, err := retry.Do(ctx, clone.Command{
    Label: "ls-remote",
    Env:   []string{"GIT_TERMINAL_PROMPT=0"},
    Args:  []string{"ls-remote", "--", url, "HEAD"},
})
```

`TransientFailure` exposes the same fail-closed classifier for callers with their own command loop. `RunnerWithWaitDelay` creates a `Runner` with a custom bound for transport child processes that retain Git's output pipe.

## License

[MIT](LICENSE).
