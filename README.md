# gtest

English | [简体中文](README.zh-CN.md)

gtest runs Go tests without relinking test binaries that have not changed. On a module whose test binaries link a large dependency tree, `go test -count=1` spends around 10 s in the linker on every call, also when nothing changed. gtest keeps each package's test binary, skips the go tool entirely when no file in the module changed, and runs the binaries in parallel. It was built for agent and edit-test loops that re-run the same packages dozens of times an hour. The gain is in reruns without a production-code change: the same tests again, a new `-run` filter, a stress run, or an edit to one package's test file (only that package relinks). After a change to production code the link still dominates, and gtest gains much less.

## Quick start

```sh
go install github.com/liukun-lk/gtest@latest

gtest -race ./pkg/...                         # like go test -race -count=1 ./pkg/...
gtest -race -run TestFoo ./pkg/foo            # a new filter does not relink
gtest -race -n 10 -count=2 -run TestFoo ./pkg/foo   # stress: 10 copies in parallel, first failure stops the rest
gtest -race -coverpkg ./... -coverprofile c.out ./pkg/...
gtest -race ./pkg/foo -- -test.short          # anything else goes to the test binary
```

Requires Go 1.26 or later; only the standard library.

## Performance

`go run ./bench` on an Apple M-series laptop (darwin/arm64, 10 CPUs, Go 1.26.0, load average 5-8), median of 3 runs, `-race`; speedups use the unrounded times. The fixture has three test packages, each linking a 61 MB test binary:

| Scenario | go test | gtest | Speedup |
|-|-|-|-|
| rerun, nothing changed (`-count=1`) | 1.96 s | 0.04 s | 52.1x |
| rerun with a new `-run` filter | 1.91 s | 0.04 s | 46.7x |
| after editing one package's test file | 1.89 s | 1.00 s | 1.9x |
| after editing code every package imports | 1.90 s | 1.08 s | 1.8x |
| stress: one test x20 | 1.80 s | 0.07 s | 27.0x |

On a production service with a 276 MB race test binary (three packages, same machine):

| Scenario | go test | gtest | Speedup |
|-|-|-|-|
| rerun, nothing changed (`-count=1`) | 9.59 s | 2.69 s | 3.6x |
| rerun with a new `-run` filter | 8.91 s | 2.22 s | 4.0x |
| after editing one package's test file | 9.03 s | 6.78 s | 1.3x |
| after editing code every package imports | 9.68 s | 8.18 s | 1.2x |
| stress: one test x20 | 48.14 s | 6.21 s | 7.8x |

Where the unchanged rerun's time goes, switching gtest's parts on one at a time (separate runs, so the first and last rows differ slightly from the tables above):

| Unchanged rerun | fixture | service |
|-|-|-|
| `go test -count=1` (relinks every package) | 1.86 s | 8.56 s |
| gtest, binary reuse only | 1.29 s | 3.98 s |
| + skip `go list` / `go test -c` when nothing changed | 1.07 s | 3.08 s |
| + no race exit sleep (all of gtest) | 0.04 s | 2.01 s |

Binary reuse removes the link; the fast path removes the go tool's up-to-date check; the exit sleep is a flat 1 s per race process. The service's remaining 2 s is its own tests.

When code every package imports changes, gtest gains much less: 1.8x on the fixture, 0.9x to 1.2x across runs on the service, depending on load. The reason is that gtest waits for all packages to link before running any, while `go test` overlaps links with test runs.

## How it differs from `go test`

What gtest does differently, and what it gives up for it:

| | `go test` | gtest |
|-|-|-|
| Linking | links every package's test binary into a temporary directory on every call; never cached | `go test -c -o <cache>/` keeps the binary; the go tool skips the link while it is up to date |
| Nothing changed | `-count=1` or a new `-run` relinks every package | a fingerprint of the module's files (path, size, mtime), go.mod, the go binary and the build environment (`GOFLAGS`, `GOOS`, `GOARCH`, `GOEXPERIMENT`, `GOTOOLCHAIN`, `CGO_*`, `CC`, `PATH` and similar) matches the last build: no `go list`, no `go test -c`. Run flags such as `-run` are not part of it |
| Race detector exit | ThreadSanitizer sleeps 1 s before every race test process exits (`atexit_sleep_ms`, default 1000) | `GORACE=atexit_sleep_ms=0` unless you set `atexit_sleep_ms` yourself |
| Repeats | `-count=N` runs the repeats in one process, one after another | `-n N -count=M` runs N copies of each binary, each running every test M times (N x M runs in total); copies count against `-p`; the first failure stops the rest |
| Build and run | pipelined per package | all packages build in one `go test -c` call (dependencies compile once), then run in parallel, at most `-p` (default: CPUs) at a time |
| Result cache | identical command on unchanged code returns cached results | none: tests always run (the binary reuse is the cache) |
| vet | runs a subset of vet checks before the tests | none: run `go vet` separately |
| Output | streamed, `-json` | `ok` / `FAIL` per package after it finishes; a failing package prints the last `-tail` lines; `-v` prints full output at the end; no `-json` |
| Flags | all test flags | `-run -skip -count -cpu -timeout -v -race -tags -ldflags -cover*`, everything else after `--` as `-test.*` (`-- -test.short -test.bench=.`) |
| Exit codes | 1 for test or build failure | 0 pass, 1 test failure, 2 build or usage error: a CI script that only checks for 1 misses build failures |
| No test files | `? pkg [no test files]` | skipped silently |

## How it works

1. Lock `<cache>/dl-gtest/<hash of module dir and build flags>/`, where `<cache>` is Go's `os.UserCacheDir()` (`~/Library/Caches` on macOS, `~/.cache` on Linux), so two runs never replace a binary the other is executing.
2. Fingerprint the module (a walk that skips directories starting with `.` or `_`; ~20 ms for 1500 files). If it matches the manifest written before the last build and every binary exists, go to step 4.
3. `go list` the packages that have tests, then `go test -c -o <cache>/r<k>/ <packages>` (packages that share a base name go into separate rounds, because `-o dir/` names binaries `<base>.test`). Write the manifest.
4. Run each binary in its package directory with `-test.paniconexit0 -test.timeout=...` and the translated flags. With `-coverprofile`, every copy writes its own profile and gtest merges them under one mode line.

The cache directory records the module directory it serves; a run removes caches whose module directory no longer exists, and `gtest -clean -C <dir>` removes that directory's caches. To drop all of them, delete `<cache>/dl-gtest`.

## Limitations

- The fingerprint uses file size and mtime, not content. A tool that rewrites a file and keeps both would leave a stale binary in place. A local `replace` in go.mod, a `go.work`, or `GOWORK` turns the fast path off; files outside the module other than the go binary and the go env file are not watched.
- With the exit sleep off, a data race in a goroutine that is still running after the last test finishes can go unreported. A race during a test still fails that test.
- A change to a package's code is about as fast as `go test`, sometimes slower: the link is the floor, and gtest waits for every package to build before running any.
- Each module directory and flag set keeps its own binaries, which can be hundreds of MB for a large service.

## Development

```sh
go vet ./... && go test ./...
go run ./bench                 # gtest vs go test on a generated fixture
go run ./bench -mod <module> -test-pkgs ./a,./b -touch-test a/a_test.go -touch-src core/core.go \
    -stress-pkg ./a -stress-run TestX   # same scenarios on your own module
```

`GTEST_NO_FASTPATH=1` turns the fast path off; the benchmark uses it to measure each optimization's share. `-debug` prints per-phase timings; `-cpuprofile` writes gtest's own CPU profile (it spends almost all of its time waiting for child processes).
