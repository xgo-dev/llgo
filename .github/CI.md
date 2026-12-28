# Shared CI policy

Workflows call `ci-prepare.yml` as their `prepare` job. Its outputs are job
outputs, not environment variables: consumers declare `needs: prepare` and use
`needs.prepare.outputs.run_code_ci == 'true'` or
`needs.prepare.outputs.run_doc_checks == 'true'`. Existing artifact dependencies
must stay in `needs` alongside `prepare`.

The implementation is in `scripts/ci_policy.py`. Keep change rules there rather
than adding path filters or independent diff commands to individual workflows.
Each workflow executes its own small prepare job; the rule implementation is
shared. The prepare job needs only Git and Python, not the LLGo toolchain. On a
PR, it loads both `ci_policy.py` and `ci_changes.py` from the event's base
commit, so edits to those modules in the PR cannot change this step's skip
decision. If either base file is unavailable (including before this policy lands
on main), prepare enables both suites. Main, tags and manual runs execute the
checked-out policy and enable both suites.

## Execution decisions

- Only `pull_request` runs may skip checks. Pushes to main, tag builds, scheduled
  runs and manual runs enable both outputs without inspecting a diff. This does
  not add new triggers to schedule-only workflows or enable tag-only publishing
  on branches.
- A PR is compared from the merge base of its event base/head SHAs to its head,
  including every commit and every changed path. Changes subsequently pushed to
  the base branch do not alter that comparison.
- Added/modified, regular non-executable `.md`, `.markdown` and `.rst` files are
  prose. Other extensions and unknown paths require code CI. `doc/_readme/**`
  and `testdata` directories are code/test inputs even when named Markdown.
- Documentation changes, README example inputs and `.github/**` changes enable
  document checks. The existing check still verifies README embedded sources
  and README links; this policy does not expand its scanning scope.
- Deletions, renames and type changes run both suites because they can remove
  linked files or packaged documents. Unavailable or invalid PR diffs also run
  both suites, with a warning. An empty diff is handled conservatively.
- The **Docs** workflow installs LLGo and executes examples, so it consumes
  `run_code_ci`, not `run_doc_checks`.

Prepare also exports `pr_head_sha` and `pr_merge_base` for benchmark consumers.
These are empty on non-PR events. If PR Git history cannot be resolved, code CI
is enabled but benchmark consumers must reject an empty merge base rather than
silently measuring a different commit.

## Runners and concurrency

`linux_runner` and `linux_large_runner` contain JSON runner labels. The upstream
`xgo-dev` repository uses its qiniu runners; workflows running in forks use
GitHub-hosted Ubuntu 24.04. Consume them with `fromJSON(...)`.

Prepare, the independent CI policy check, and PR-close cancellation select their
runner directly from the workflow repository owner: they cannot wait for prepare
outputs. These are the only bootstrap exceptions to centralized runner selection,
and the contract tests check that their labels match the policy. CI gates use
`linux_runner`, with a hosted fallback if preparation fails before producing outputs. This
keeps ordinary PR startup and completion jobs out of the hosted runner queue.

The amd64 Pixi environment checks, release artifact verification, Linux
sysroot generation, snapshot cross-build, package/container validation, and
installer distro containers use `linux_large_runner`. WinGet manifest
preparation uses `linux_runner`. The sysroot job first verifies Docker daemon
access and a privileged container's mount capability, even on cache hits;
cache misses also exercise QEMU/binfmt registration before cross-building.
Native ARM64, Windows and macOS coverage keeps its existing architecture and
runner selection. Public-network link checks and tag publishing keep their
explicitly selected hosted runners.

Release artifact tests explicitly install Clang on Linux for the native
assembly shared-library fixture; `install-llvm: false` does not provide it on
minimal runners. The main Linux LLGo test job uses a private LLDB launcher that
skips initialization files and clears the debuginfod server list. Ubuntu's
system LLDB initialization file otherwise enables its symbol server even when
`DEBUGINFOD_URLS` is empty. Tests retain local symbol lookup without waiting
for external symbol servers.

PR updates share a concurrency group and cancel superseded runs. Main pushes
use a separate main group and also cancel superseded runs. Tags and other
events use `github.run_id` to keep their runs independent. Workflow-level concurrency cannot consume
prepare outputs; `test_ci_workflows.py` enforces the common expression instead.
The reusable prepare workflow has no concurrency group of its own.

Closing or merging a PR cancels its existing CI runs. The `PR closed` workflow
handles `pull_request_target: closed` using only the base commit's cleanup
script (`github.sha`), never PR code, artifacts, dependencies or caches. Only
that job receives Actions write permission. It uses qiniu upstream and hosted
Ubuntu in forks. It does not enter any PR's concurrency group.

The script snapshots active `pull_request` runs, matches their PR association,
and cancels individual run IDs only when their creation/start time precedes the
close event. Runs in the same second as the close and manual reruns are preserved.
It rechecks each run and the live PR state before cancellation; a reopened PR or
a different close event stops cleanup. Fork runs with no PR association require
a matching head repository/branch used by exactly one historical PR; ambiguous
heads are preserved. API failures fail the cleanup job without broad cancellation.
GitHub does not provide an atomic run-attempt/state-and-cancel operation, so a
run that finishes and is manually rerun between its final check and POST remains
a narrow API race; new run IDs after a reopen are never cancellation candidates.

Concurrency keys use workflow filenames, independent of display names. Contract
tests discover both `.yml` and `.yaml` files and traverse all jobs and local
reusable workflows. CI gates use `always() && !cancelled()` so cancellation can
stop them too. The close policy takes effect after merge to main.

Every workflow that uses prepare has a uniquely named `CI gate (...)` job. It
runs even if prepare fails and reports that failure. Branch protection should
require the gates for PR workflows, the relevant code/document checks, and
**CI policy**. Requiring only downstream jobs does not distinguish a prepare
failure from an intentional docs-only skip. The gate checks preparation, not
the result of every downstream job; it does not replace those required checks.

The benchmark publisher checks the triggering run's artifacts separately for
native and WASM results before invoking either publisher. A successful docs-only
run has no benchmark artifacts and is a normal no-op. External benchmark
notifications run on upstream pushes, including documentation changes.

## Workflows on `dev`

- **CI** (`.github/workflows/ci.yml`): runs `prepare`, native Linux/macOS/Windows
  package tests and curated smoke gates, Go formal verification models, Lean 4
  core-lib proofs, and `ci-gate`, using `.github/actions/setup-clang` (pinned
  LLVM 23) and `.github/actions/setup-llgo-cache`.
- **Full Compatibility** (`.github/workflows/compat.yml`): runs deep
  `test/std`, `test/go`, `test/goroot`, `_demo/go`, Linux `arm64`,
  embedded/Wasm, and self-host suites on pushes to `dev` and nightly schedules.
- **Release** (`.github/workflows/release.yml`): builds, verifies, and
  publishes pure-Go LLGo releases.
- **Notify benchmarks** (`notify-benchmarks.yml`) sends the exact `dev` push SHA
  to `llgo-test/benchmarks` with `llgo-dev-updated`. A manual run on `dev`
  repeats that request. Published tags, including prereleases, send
  `llgo-newgen-released` for performance and compatibility. The release
  workflow notifies directly after creating a release with `GITHUB_TOKEN`.
  A failed dispatch does not block the rest of the release.
  Configure `BENCHMARKS_DISPATCH_TOKEN` for the receiving repository and
  optionally set `BENCHMARKS_REPOSITORY` to point to a test receiver. Install
  the receiver workflows on its default branch first. Pull requests exercise
  the payload locally without the secret.

## Release publishing

The pure-Go LLGo release workflow is `.github/workflows/release.yml`.
On release-related PRs, `workflow_dispatch`, and `v*` tag pushes, `build-artifacts`
runs GoReleaser v2 (`CGO_ENABLED=0`) to produce all 7 pure-Go archives
(`linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`,
`windows/arm64`, `windows/386`), 4 Linux DEB/RPM packages (`amd64`, `arm64`),
and `checksums.txt`, then verifies every archive's SHA-256 checksum, binary
architecture, and required layout (`bin/llgo`, `targets/wasi.json`, licenses)
alongside Unix installer unit tests (`test/installer/install_sh_test.sh` and
`test/installer/install_local_test.sh`).

`verify-archives` runs native archive smoke tests on Linux (`amd64`), macOS
(`arm64`), and Windows (`amd64` and WOW64 `386`), plus Windows installer unit
tests (`test/installer/install_ps1_test.ps1`). Draft PRs skip the macOS leg to
conserve hosted macOS runner capacity, matching `ci.yml`. `verify-linux-packages`
installs the DEB and RPM packages in clean Ubuntu and Fedora containers via
`.github/linux/test-packages.sh` and builds/runs the `Dockerfile` image. These
verification jobs gate tag publishing and require no `FURY_TOKEN`.

On `v*` tag pushes in `xgo-dev/llgo`, `publish-release` publishes the GitHub
Release assets (uploading with `--clobber` if the release was already created
via the GitHub Releases UI, or creating a new release/prerelease otherwise) and
pushes multi-arch (`linux/amd64`, `linux/arm64`) container images to GHCR using
`GITHUB_TOKEN` with `packages: write`. Stable `vX.Y.Z` tags also upload DEB/RPM
packages to Gemfury via a `chmod 600` `curl --config` file using `FURY_TOKEN`
(account `goplus` by default, overridable with `FURY_ACCOUNT`). Prerelease tags
publish GitHub assets and versioned container tags without uploading to Gemfury.

For manual recovery or re-packaging of an existing tag from `dev`, dispatch
`.github/workflows/release.yml` via `workflow_dispatch` with `tag=<vX.Y.Z...>`
and `publish=true` (with optional `skip_macos_verify=true` if GitHub-hosted
macOS arm64 runners are experiencing a capacity outage).

## Validation

The independent **CI policy** workflow runs on every PR and main push. It tests
Git histories, failure fallbacks, runner selection, output propagation, matrix
coverage, release dependencies, main concurrency, and missing benchmark artifacts.
It is deliberately not gated by the code it validates.

Locally, install `scripts/requirements-ci.txt` in a Python environment and run:

```sh
python -m unittest discover -s .github/scripts -p 'test_*.py' -v
actionlint -shellcheck= .github/workflows/*.yml
```
