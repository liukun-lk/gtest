# gtest

[English](README.md) | 简体中文

gtest 用来跑 Go 测试，没有变化的测试二进制不会重新链接。如果模块的测试二进制要链接一棵很大的依赖树，`go test -count=1` 每次调用都要在链接器上花掉 10 秒左右，代码没改也一样。gtest 会保留每个包的测试二进制；模块里没有文件变化时完全不调用 go 工具；最后并行执行这些二进制。它是为 agent 和「改代码—跑测试」循环设计的，这类场景一小时里会把同一批包重跑几十次。收益集中在没有改生产代码的重跑：原样再跑一遍、换一个 `-run` 过滤条件、压测，或者只改了某个包的测试文件（只重链这一个包）。生产代码改动后，链接仍是主要耗时，gtest 的优势明显变小。

## 快速上手

```sh
go install github.com/liukun-lk/gtest@latest

gtest -race ./pkg/...                         # like go test -race -count=1 ./pkg/...
gtest -race -run TestFoo ./pkg/foo            # a new filter does not relink
gtest -race -n 10 -count=2 -run TestFoo ./pkg/foo   # stress: 10 copies in parallel, first failure stops the rest
gtest -race -coverpkg ./... -coverprofile c.out ./pkg/...
gtest -race ./pkg/foo -- -test.short          # anything else goes to the test binary
```

需要 Go 1.26 及以上，只依赖标准库。

## 性能

`go run ./bench`，Apple M 系列笔记本（darwin/arm64，10 核，Go 1.26.0，负载 5–8），开启 `-race`，取 3 次运行的中位数，加速比按未取整的耗时计算。fixture 的三个包各链接一个 61 MB 的测试二进制：

| 场景 | go test | gtest | 加速比 |
|-|-|-|-|
| 代码没变，重跑（`-count=1`） | 1.96 s | 0.04 s | 52.1x |
| 换一个新的 `-run` 过滤条件 | 1.91 s | 0.04 s | 46.7x |
| 只改了一个包的测试文件 | 1.89 s | 1.00 s | 1.9x |
| 改了所有包都依赖的代码 | 1.90 s | 1.08 s | 1.8x |
| 压测：单个测试跑 20 遍 | 1.80 s | 0.07 s | 27.0x |

一个线上服务，race 测试二进制 276 MB（三个包，同一台机器）：

| 场景 | go test | gtest | 加速比 |
|-|-|-|-|
| 代码没变，重跑（`-count=1`） | 9.59 s | 2.69 s | 3.6x |
| 换一个新的 `-run` 过滤条件 | 8.91 s | 2.22 s | 4.0x |
| 只改了一个包的测试文件 | 9.03 s | 6.78 s | 1.3x |
| 改了所有包都依赖的代码 | 9.68 s | 8.18 s | 1.2x |
| 压测：单个测试跑 20 遍 | 48.14 s | 6.21 s | 7.8x |

代码没变时的重跑，逐项打开 gtest 的优化，看时间分别省在哪里。这张表是单独一轮测量，第一行和最后一行与上面的表略有出入：

| 代码没变，重跑 | fixture | 线上服务 |
|-|-|-|
| `go test -count=1`（每个包都重链） | 1.86 s | 8.56 s |
| gtest，只复用二进制 | 1.29 s | 3.98 s |
| + 没有改动时跳过 `go list` 和 `go test -c` | 1.07 s | 3.08 s |
| + 去掉 race 退出等待（即完整的 gtest） | 0.04 s | 2.01 s |

复用二进制省掉了链接；快速路径省掉了 go 工具检查产物是否最新的时间；race 退出等待是每个 race 进程固定的 1 秒。线上服务剩下的 2 秒是测试本身的运行时间。

改了所有包都依赖的代码时，gtest 的优势明显变小：fixture 上是 1.8x，线上服务多次测量在 0.9x 到 1.2x 之间，取决于机器负载。原因是 gtest 要等所有包链接完成才开始运行，而 `go test` 会让链接和测试运行交叠进行。

## 和 `go test` 的区别

gtest 做了哪些不同的事，又为此放弃了什么：

| | `go test` | gtest |
|-|-|-|
| 链接 | 每次调用都把每个包的测试二进制链接到临时目录，链接结果不缓存 | 用 `go test -c -o <cache>/` 保留二进制，产物是最新的就由 go 工具自己跳过链接 |
| 代码没变 | `-count=1` 或换一个 `-run` 都会把每个包重链一遍 | 模块文件（路径、大小、mtime）、go.mod、go 可执行文件和构建环境（`GOFLAGS`、`GOOS`、`GOARCH`、`GOEXPERIMENT`、`GOTOOLCHAIN`、`CGO_*`、`CC`、`PATH` 等）的指纹与上次构建一致时，不调用 `go list`，也不调用 `go test -c`。`-run` 这类运行参数不计入指纹 |
| race 进程退出 | ThreadSanitizer 在每个 race 测试进程退出前休眠 1 秒（`atexit_sleep_ms`，默认 1000） | 设置 `GORACE=atexit_sleep_ms=0`；环境中已设置 `atexit_sleep_ms` 时保留原值 |
| 重复运行 | `-count=N` 在同一个进程里一遍接一遍串行跑 | `-n N -count=M` 为每个二进制起 N 个副本，每个副本把每个测试跑 M 遍，共 N x M 遍；副本数计入 `-p` 的并发上限；第一个失败后停掉其余副本 |
| 构建与运行 | 按包流水线进行 | 所有包在一次 `go test -c` 调用里编完（依赖只编一次），然后并行运行，同时最多 `-p` 个（默认等于 CPU 数） |
| 结果缓存 | 代码没变且命令相同时直接返回缓存结果 | 没有结果缓存，测试总会真正执行（复用二进制本身就是它的缓存） |
| vet | 跑测试前先执行一部分 vet 检查 | 不执行，需要的话单独跑 `go vet` |
| 输出 | 流式输出，支持 `-json` | 每个包跑完后打印一行 `ok` 或 `FAIL`；失败的包打印最后 `-tail` 行输出；`-v` 在最后打印完整输出；不支持 `-json` |
| 参数 | 支持所有测试参数 | 支持 `-run -skip -count -cpu -timeout -v -race -tags -ldflags -cover*`；其他参数写在 `--` 之后，以 `-test.*` 形式传入（`-- -test.short -test.bench=.`） |
| 退出码 | 测试失败或构建失败都是 1 | 0 通过，1 测试失败，2 构建失败或参数错误；只检查退出码 1 的 CI 脚本会漏掉构建失败 |
| 没有测试文件的包 | 打印 `? pkg [no test files]` | 直接跳过，不输出 |

## 工作原理

1. 给 `<cache>/dl-gtest/<模块目录和构建参数的哈希>/` 加锁（`<cache>` 是 Go 的 `os.UserCacheDir()`：macOS 上为 `~/Library/Caches`，Linux 上为 `~/.cache`），保证两次运行不会替换掉对方正在执行的二进制。
2. 计算模块指纹：遍历模块目录，跳过以 `.` 或 `_` 开头的目录；1500 个文件约 20ms。如果和上次构建前写下的 manifest 一致，并且所有二进制都还在，直接跳到第 4 步。
3. 用 `go list` 找出有测试的包，然后执行 `go test -c -o <cache>/r<k>/ <packages>`，最后写 manifest。基名相同的包放进不同的轮次，因为 `-o dir/` 会把二进制命名为 `<base>.test`。
4. 在每个包的目录里执行对应的二进制，带上 `-test.paniconexit0 -test.timeout=...` 和转换后的参数。指定了 `-coverprofile` 时，每个副本各写一份 profile，最后由 gtest 合并，只保留一行 mode。

每个缓存目录都记录了它所属的模块目录。每次运行都会删除所属模块目录已经不存在的缓存；`gtest -clean -C <dir>` 删除指定目录的缓存。要清除全部缓存，删除 `<cache>/dl-gtest` 目录。

## 局限

- 指纹看的是文件大小和 mtime，不看内容。如果某个工具改写文件后大小和 mtime 都没变，gtest 会继续用旧的二进制。go.mod 里有本地 `replace`、存在 `go.work` 或设置了 `GOWORK` 时，快速路径自动关闭；模块之外的文件只监视 go 可执行文件和 go env 文件。
- 关掉退出等待后，最后一个测试结束时仍在运行的 goroutine 如果发生 data race，可能不会被报告。测试运行过程中出现的 race 照样会让该测试失败。
- 包的代码改动后，gtest 和 `go test` 速度相当，有时更慢：链接耗时是硬下限，而且 gtest 要等所有包编译完成才开始运行。
- 每个模块目录和每组构建参数都各自保存一份二进制，大型服务可能占用几百 MB。

## 开发

```sh
go vet ./... && go test ./...
go run ./bench                 # gtest vs go test on a generated fixture
go run ./bench -mod <module> -test-pkgs ./a,./b -touch-test a/a_test.go -touch-src core/core.go \
    -stress-pkg ./a -stress-run TestX   # same scenarios on your own module
```

`GTEST_NO_FASTPATH=1` 关闭快速路径，bench 用它来单独量出每项优化的贡献。`-debug` 打印各阶段耗时；`-cpuprofile` 输出 gtest 自身的 CPU profile（它几乎所有时间都在等子进程）。
