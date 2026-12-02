# Development

This page is the working reference for building, testing and checking your work
before you open a pull request. `CONTRIBUTING.md` covers the process around a
change: issues, branches, commit format and sign-off.

`make help` at the repository root lists every target, grouped, and each module
has its own. Neither list is repeated here, because a copy of a target list goes
stale and the generated one cannot.

```bash
make help                 # the root targets
make -C controller help   # any module's targets
make show-versions        # every tool version CI pins
```

## Getting the tools

You need Go, and on macOS you need GNU Make 4, because the version Apple ships is
3.81 and the root `Makefile` refuses to run under it. `brew install make` gives
you `gmake`.

Everything else is optional until a target asks for it, and a target that needs a
missing tool says so and tells you how to get it.

The repository also ships a [Flox](https://flox.dev/) environment at the root that
pins the whole toolchain, including GNU Make, at the versions CI uses:

```bash
brew install flox        # or see https://flox.dev/docs/install-flox/install
flox activate            # works from the root or from any module
```

**Flox is offered, not required.** Every target runs from whatever is on your
`PATH`. Use Flox if you want the pinned set without thinking about it, and skip it
if you would rather manage the tools yourself.

## The local loop

```bash
make build                # compile every module, binaries into bin/
make test                 # every module's own test suite
make coverage             # the same suites, with a per-module coverage table
make -C controller lint   # one module, when that is all you changed
```

`make test` already writes a coverage profile per module into `coverage/`.
`make coverage` re-runs the collecting modules from scratch and reports;
`make coverage-report` skips the run and reports on the profiles that are
already there. `go tool cover -html=coverage/<module>.out` opens one.
**No threshold gates a merge, and the percentage is not a measure of how well
tested anything is** — read [coverage-policy.md](coverage-policy.md) before
quoting one in a review.

Each module answers the same four verbs, so `make -C <module> {build,test,lint,fmt}`
works for `agent`, `cli`, `controller`, `controller/nico-sim`,
and `os-image`.

For the NVKE controller (`controller/`) specifically, `make -C controller generate` regenerates the
OpenAPI client, server and models from `api/openapi.yaml`. **It is the one most
easily forgotten.** The generated files are committed, so changing the spec
without regenerating leaves them stale and CI will catch it.

## Choose your test environment

Select tests by the changed behavior and its required dependencies.
Keep unit and integration tests for logic and failure handling.
End-to-end (E2E) tests exercise complete operations across NVKE components.
`nico-sim` provides both `nico-containers` and `nico-vms`.

| Change depends on | Environment and test |
|---|---|
| Kubernetes lifecycle behavior | Use `nico-containers` through `nico-sim` when container nodes reproduce the required behavior. |
| OS image boot, kernel, cloud-init, storage, or first-boot behavior | Build the changed image. Run its [boot tests](../os-image/README.md). Boot that artifact with `nico-vms` for the relevant lifecycle. |
| Control plane nodes as pods of `cluster-api-provider-podvm` | Use the [kind host cluster for the pod VM provider](../controller/hack/podvm-kind/README.md) on one Linux machine with KVM. `make test-e2e-podvm-ci` runs it with no person, with the scenarios of that folder and then the specs of the `podvm` entry of `controller/test/e2e`. The advisory lane `PodVM E2E` runs that target on amd64 in five legs, one for each value of `PODVM_E2E_LEG`, and the legs together run the entries of the `podvm` backend but one, which [the page of the suite](../controller/test/e2e/README.md#the-podvm-backend) names. |
| NVIDIA hardware behavior | Coordinate with [NVIDIA maintainers](../MAINTAINERS.md) or [code owners](../.github/CODEOWNERS) to arrange suitable simulation or hardware testing. |

For example, test etcd defragmentation near its quota with `nico-containers`
when the change concerns maintenance logic.
Make sure that the threshold triggers maintenance and that etcd stays healthy.
The [container backend](../controller/nico-sim/README.md#nico-containers)
shares the host kernel and simulates cloud-init.

For NVIDIA hardware testing, agree on the environment and testing owner during
the issue or design discussion.
Use real hardware when a simulation cannot reproduce the dependency.
Use the [qualification guide](qualification/overview.md) for the existing hardware workflow.

Use the existing [E2E suite](../controller/test/e2e/README.md#adding-new-tests)
and [simulator setup](../controller/nico-sim/README.md#selecting-a-backend).
Add or extend a scenario that exercises the changed operation.
The [core PR suites](../controller/test/e2e/README.md#useful-ginkgo-cli-commands)
cover creation, readiness, deletion, and access cleanup.
Run the relevant scenario explicitly when the change falls outside that coverage.

## Before opening a pull request

```bash
make preflight
```

That works out which modules you changed, then lints and tests those, and adds
the workspace and licence-header checks when your change touched what they cover.
It prints what it is about to run, and what it is not covering, before it runs
anything.

Also run the tests selected in [Choose your test environment](#choose-your-test-environment).
Record their results in the PR template's Testing section.

When your change touches the workspace, preflight runs `make work-check`. That is
not read-only: it runs `go work sync` and `go mod tidy` in every module, so it can
rewrite `go.mod`, `go.sum` and `go.work.sum` under you. It reaches a Go module
proxy whenever the module or checksum data it needs is not already in your
module cache, so on a cold cache it needs network access. Commit what it
changes, or stash first if you want a clean tree. See
[go-workspace.md](go-workspace.md).

Scope it yourself when you want to:

```bash
make preflight MODULES=cli
make preflight PREFLIGHT_BASE=upstream/main
```

The full set, if you would rather run everything:

```bash
make build test           # compile and test every module
make work-check           # workspace and module manifests agree
make license-header-check # every source file carries the Apache-2.0 header
```

Run `make work-sync` and commit everything it changes whenever you touch a
`go.mod`. Dependencies are public and downloaded into the Go module cache as
needed; no NVIDIA-internal repository access is required.

## What you cannot reproduce locally

The merge gate runs all of its members on every pull request whatever you
touched, because a called workflow ignores its own `paths:` filter. See
[the workflow guide](../.github/workflows/README.md). So a local run narrows what
can newly fail, not what runs.

These are the checks where a local answer will differ from CI, and why:

| check | why it differs |
|---|---|
| the CAPD end-to-end suite | `make test-e2e-backend-ci` refuses to start unless the host is Linux on amd64. On a Mac it stops before it reaches Docker. |
| the gofail suite | `make -C controller e2e-gofail` needs PostgreSQL, an envtest API server and a Temporal dev server. |
| CodeQL, Scorecard, dependency review | these need GitHub-side infrastructure and have no local form. |
| version strings | a CI checkout is shallow and carries no tags, so `git describe` there returns a commit where your full clone returns a tag. Both are correct. |

## Documentation

`docs/` holds the longer-form guides. [`go-workspace.md`](go-workspace.md) is the
one to read first if a workspace or module check fails.
