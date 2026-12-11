# Repository Guidelines

## Project Structure & Module Organization

Codis uses Go modules (`go.mod` / `go.sum`, `go 1.26.1`) as its default build path; the module is `github.com/CodisLabs/codis`. Executable entry points live in `cmd/` (`dashboard`, `proxy`, `admin`, `ha`, `fe`, `shake`). Core packages live in `pkg/`, including proxy routing, topology management, models, Redis protocol helpers, and utilities. Runtime configs are under `config/`. Deployment resources are in `deploy/` and `ansible/`. Documentation and images are in `doc/`; examples and helper scripts are in `example/` and `scripts/`. Embedded engine sources are in `extern/`: Valkey 9.2.1 is the engine `codis-server` builds from, and the Redis 8.6.3 tree is a temporary legacy baseline; the `cgo_jemalloc` build tag uses `third_party/jemalloc-go` via `go.mod` replace. Old `vendor/` and `Godeps/` directories have been retired.

## Build, Test, and Development Commands

- `make`: builds all binaries, embedded Valkey 9.2.1 Codis Server, frontend assets, and default configs.
- `make gotest`: runs `go test ./cmd/... ./pkg/...` after preparing build dependencies.
- `make gobench`: runs package benchmarks with inlining disabled.
- `make codis-proxy` or `make codis-dashboard`: builds one binary and refreshes its default config.
- `make clean`: removes `bin/`, `scripts/tmp`, and test temp files.
- `make distclean`: also cleans the embedded engine trees (Valkey 9.2.1 and the legacy Redis 8.6.3 baseline) and jemalloc build output.

## Coding Style & Naming Conventions

Use standard Go formatting: run `gofmt` on changed `.go` files. Follow existing naming: short lowercase package names, clear exported identifiers, and `*_test.go` beside the package under test. Preserve the project’s error style (`log.PanicError`, utility wrappers, and explicit error returns). Do not restore old vendor/Godeps dependency paths or downgrade from Go modules to GOPATH builds unless that is the explicit task.

## Testing Guidelines

Tests use Go’s built-in `testing` package. Add focused unit tests near changed code, using names like `TestFormatClientList` or `TestClientListRequiresAuth`. Run `make gotest` before submitting changes. For proxy or topology changes, prefer targeted package tests first, for example `go test ./pkg/proxy -run TestName`, then run the full command.

## Commit & Pull Request Guidelines

Recent history uses concise imperative or scoped summaries such as `utils: close redis connection immediately` and `fix issue #1453, ...`. Keep commits focused and reference issues when relevant. Pull requests should describe the behavior change, compatibility impact, test commands run, and any operational notes. Include screenshots only for dashboard or frontend-facing changes.

## Agent-Specific Instructions

Avoid editing generated build output in `bin/` or vendored code unless the task specifically requires it. Preserve user changes in the working tree. Prefer small, compatible fixes over broad rewrites; this project values stable Redis/proxy behavior and backward compatibility.

Before provisioning or reusing Linux hosts for real-machine validation, select the single-host or three-host topology in [the deployment contract](doc/validation/deployment_contract_zh.md). Follow its role, port, and readiness tables. Record any topology override explicitly authorized by the user before provisioning.

## Project Knowledge Base

Documentation is layered so you load only what the task needs: **this file → `doc/README.md` (the index, one line per document) → the specific document → the code anchors that document names.** Start every non-trivial task by reading `doc/README.md` and choosing documents by their one-line descriptions. Do not locate documentation by fuzzy-searching the repository for topic keywords; grep code only after reading the relevant document, and search for the file paths or identifiers it names. When you add or move a document, update `doc/README.md` (or the sub-index it lives under) in the same change so the chain stays intact.

Four documents have standing relevance beyond their topic:

- `doc/architecture_zh.md`: read before architecture-sensitive changes, bug root-cause analysis, or module onboarding. Its 代码地图 section is the entry point into the code.
- `doc/capability_boundaries_zh.md`: check what each capability supports and explicitly does not before changing behavior or making promises about it.
- `doc/build_and_release_zh.md`: build, test, and release constraints.
- `doc/validation/README.md`: real-machine (Linux) validation status per capability. Consult it before claiming a capability is validated; local macOS tests do not count, and new real-machine runs must be recorded there.

Hard constraints worth repeating here:

- Do not run a full `go mod tidy` to "fix" the module graph; drive minimal, mechanical `go.mod`/`go.sum` changes from the commands that actually verify the change.
- Regenerate `config/dashboard.toml` with `go run ./cmd/dashboard --default-config` (prints `DefaultConfig` with comments), not `Config.String()`.
- Embedded engine sources are pinned under `extern/valkey-9.2.1/` (Valkey 9.2.1, the engine `codis-server` builds from) and `extern/redis-8.6.3/` (legacy baseline); both must stay git-tracked so patches show up in `git status`.
- Building `codis-server` requires a C/C++ toolchain, autotools (`gcc`, `gcc-c++`, `autoconf`, `automake`, `libtool` on EL/Rocky or apt equivalents) and `python3` (the upstream `commands.def` generation rule is silently skipped without an interpreter, so the Makefile enforces it and passes `PYTHON=python3`); jemalloc configure/make runs automatically.
- The Redis 8.6.3 tree and the `make codis-server-redis8` target (independent recipe, `config/redis8.conf` / `config/sentinel8.conf`) are retained temporarily as the legacy baseline. Do not delete them until `doc/validation/README.md` records Linux A0–A8 for the Valkey engine.
- On darwin, `/bin/true` and `/bin/false` usually live under `/usr/bin`; in `os/exec` tests use `exec.LookPath` or a multi-path fallback instead of hardcoding `/bin/xxx`.
- Use `python3`, not `python`, for repository scripts.
