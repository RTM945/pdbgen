# pdbgen 成熟度评估

状态：已完成
更正：第 2、6 节里"资产对得上"和热点玩家的说法原来说过头了，已改，原因见[最终验收](2026-12-23-maintenance-readiness.md)
日期：2026-12-23　基准：`9625ee3`（内容同 `origin/master` 的 `a761c6a`），加上未提交的[收尾修复](2026-12-23-final-fixes.md)

# 1. 总体评价

**8.7 / 10**（修改前 7.9，都是第 2 节 13 项的平均）。核心设计不用动。这一轮查出两个运行时缺陷，都已经修复：
- 严重的一个：等 COMMIT 结果时网络断开，框架会把可能已经提交的事务当成没有提交。
- 轻的一个：写网络时被取消或到期，返回的错误认不出来。

| 问题 | 回答 |
|---|---|
| 能不能用在生产 | 能，前提是用上这次的修复，并做到第 7 节里归业务和运维的几件事 |
| 核心架构要不要改 | 不要。约 20 万个随机事务和参考模型对照，没有不一致 |
| 最大的优势 | 约束明确，用错当场失败；一次读改写只要 4 次往返；运行时代码少，能整个读懂 |
| 最大的短板 | 没有真实的线上运行数据。所有结论来自一台机器上的测试 |
| 三个最大的风险 | 1. 业务不处理 `ErrCommitUnknown`，或者重试时不带请求 ID；2. 绕过框架写库（手写 SQL、GM 工具、`lock="none"` 的表）；3. 主备切换、真实跨机网络没有测过 |
| 要不要继续集中开发 | 不要。转入维护，改动由线上问题和业务需求决定 |
| 这次的代码值不值得 | 生产代码的修复值得。测试代码增加较多，换来的是一个别的方法没有发现的严重缺陷 |
| 10 分还差什么 | 线上运行的证据，不是代码 |

# 2. 评分

10 分的标准：有对应机制，有能抓住破坏的测试，并且有生产环境的证据。没有生产证据的项最高给 9 分。

| 维度 | 前 | 后 | 依据 | 还值得投入吗 |
|---|---|---|---|---|
| 架构合理性 | 9 | 9 | 一个事务入口、一张身份表、提交前统一落库，职责清楚 | 不 |
| 事务正确性 | 6.5 | 9 | P1-01 已修复，有直接的回归测试 | 不 |
| 并发安全 | 9 | 9 | 隔离级别写明，锁的归属有检查，`-race` 无竞态 | 不 |
| 数据一致性 | 7.5 | 9 | 模型测试和参考模型比；购买示例逐个请求和订单比；长跑只核对资产两边相等，看不出整个请求多做一遍 | 不 |
| 代码生成 | 8 | 9 | 参数名统一分配；fuzz 用类型检查代替编译 | 不 |
| DDL 安全性 | 8.5 | 9 | 随机表结构在真实的库上建表、升级、再核对 | 不 |
| 性能设计 | 8.5 | 8.5 | 往返次数没有变；没有生产负载的数据 | 有数据再说 |
| API 易用性 | 8.5 | 8.5 | 见第 7.3 节 | 不 |
| 测试质量 | 7.5 | 9 | 以前没有随机的状态测试，也没有丢 COMMIT 结果的测试 | 不 |
| 可观测性 | 8 | 8 | 见第 6.4 节 | 业务侧接入 |
| 故障恢复 | 6 | 8.5 | 响应丢失、连接被杀、取消都有测试；主备切换没有 | 上线前演练 |
| 复杂度控制 | 8 | 8 | 生产代码基本没有增加；见第 7.4 节 | 不 |
| 生产可用性 | 7 | 8 | 证据不足：没有线上运行，没有长时间的运行 | 是，靠运行 |

# 3. 不变量

源码位置写函数名。没有特别说明的测试都在 `dbpool`。`TestEntityModel` 简称"模型测试"。

| # | 不变量 | 靠什么保证 | 测试 | 剩余风险 |
|---|---|---|---|---|
| 1 | 一个事务里一行只有一个对象 | `transaction.AddCachedRecord` | 模型测试、`TestSameRowReturnsSameCachedRecord` | 手写查询不登记 |
| 2 | 读到新值时不覆盖没落库的修改 | `transaction.refresh`，返回 `ErrRowChanged` | 模型测试、`TestDirtyRecordNotOverwritten` | 改完没有再读就发现不了，靠锁 |
| 3 | `ErrRowChanged` 被吞掉也会回滚 | `transaction.conflict` | `TestSwallowedRowChangedStillRollsBack` | 无 |
| 4 | 只更新改过的列 | 脏位、`dbctx.UpdateStmt` | 模型测试、`TestRedEnvelopeUpdateOnlyDirtyColumns` | 无 |
| 5 | 值没变不算修改 | 生成的 `SetXxx` | 模型测试 | float 的 NaN 会误报 `ErrRowChanged`，结果是回滚，不会写错 |
| 6 | 落库没有命中行就失败 | `transaction.flush`，返回 `ErrRowNotFound` | 模型测试、`TestFlushMissingRowFails` | 无 |
| 7 | 回滚后内存恢复 | 快照、`transaction.rollback` | 模型测试、`TestRollbackRestores*` | 业务自己的结构体要自己恢复 |
| 8 | 插入被回滚的对象可以再插入 | 插入前拍快照 | 模型测试、`TestRolledBackInsertCanBeRetried` | 无 |
| 9 | 删除的行查不到、不能再改 | `IsDeleted`、`PanicDeleted` | 模型测试、`TestDeleteHidesRowInTransaction` | 无 |
| 10 | 条件列有没落库的修改时不能按它查 | `CheckPredicate` | 模型测试、`TestQueryByModifiedColumnPanics` | 手写 SQL 不检查 |
| 11 | 有没落库的删除时不能带 LIMIT 查 | `CheckNoPendingDelete` | 模型测试、`TestCheckNoPendingDelete` | 同上 |
| 12 | 没有持有锁就不能改别人的行 | `markForeign`、`PanicForeign` | 模型测试、`TestOwnedRowNeedsItsLock` | `lock="none"` 的表不检查 |
| 13 | 事务结束后对象不能再改 | `transaction.end`、`Detach` | 模型测试、`TestRecordDetachedAfterTransaction` | 无 |
| 14 | 按值拷贝的副本不能改 | `self` 指针 | 模型测试、`TestCopiedEntityCannotBeModified` | 副本仍然可以读 |
| 15 | 拿到锁之后读到最新的提交 | BEGIN 写明 READ COMMITTED | `TestLockWaitReadsCommitted` | 无 |
| 16 | 不确定的提交不会当成失败 | `sqlTx.Commit`、`notCommitted` | `TestCommitResponseLost`、`TestNotCommitted` | 业务要处理这个结果 |
| 17 | 钩子只在结果确定后执行，最多一次 | `procedure` | 模型测试、`TestAfterCommitRunsAfterCommit` | 提交后进程崩溃，钩子就丢了，见第 7.2 节 |
| 18 | 连接不泄漏、不带着旧事务给别人用 | `sqlTx.release` | `TestPoolSizes`、`TestSoak` | 无 |
| 19 | 同一份定义总是生成同样的、能编译的代码 | `paramNames`、`symbols.go` | `TestGenerateRandom`、`FuzzGenerate` | 随机测试覆盖的名字有限 |
| 20 | DDL 执行后和定义一致 | `gen/ddl` | `TestRandomDDLRuns` | 见第 7.5 节 |

模型测试有没有用，是故意改坏运行时验证的：11 种改法，每种只改一处，比如回滚不恢复内存、不检查命中 0 行。第一版漏了 2 种，把别的连接的修改集中到读过的行上之后，11 种全部抓到。其中 2 种只有 60 个种子里的 1 个能抓到，所以改了事务代码要多跑一会儿。

# 4. 事务故障

| 故障 | 数据库 | 返回 | 内存 | 钩子 | 测试 |
|---|---|---|---|---|---|
| 连接池等不到连接 | 没有事务 | `ErrTimeout` | 不变 | 无 | `TestPoolExhausted` |
| 锁被占用、等锁超时 | 回滚 | `ErrAdvisoryLockNotAcquired` | 不变 | 无 | `TestBeginFailures` |
| 等锁时连接被杀、调用方取消 | 回滚 | 57P01、`context.Canceled` | 不变 | 无 | `TestBeginFailures` |
| 回调返回错误、panic、`Goexit` | 回滚 | 原错误、原 panic | 恢复 | AfterRollback | 模型测试、`TestGoexitRollsBack` |
| SQL 出错、落库失败 | 回滚 | 原错误 | 恢复 | AfterRollback | 模型测试 |
| 超过预算 | 回滚 | `ErrTimeout` | 恢复 | AfterRollback | `TestExpiredBudgetBeforeCommitRollsBack` |
| 写网络时被取消、到期 | 回滚 | `context.Canceled`、`ErrTimeout` | 恢复 | AfterRollback | `TestInterruptedWriteIsClassified` |
| 发 COMMIT 之前连接已经断了 | 回滚 | 原错误 | 恢复 | AfterRollback | `TestCommitConnectionLost` |
| COMMIT 时 PostgreSQL 报 ERROR | 回滚 | 原错误 | 恢复 | AfterRollback | `TestCommitDeferredConstraintFailure` |
| **COMMIT 发出后连接断开** | **不确定** | `ErrCommitUnknown` | 保留 | 都不执行 | `TestCommitResponseLost`（**以前返回原错误、恢复内存、执行 AfterRollback**） |
| 等 COMMIT 时后端被杀 | 不确定 | `ErrCommitUnknown` | 保留 | 都不执行 | `TestCommitConnectionLost` |
| 等 COMMIT 超时 | 不确定 | `ErrCommitUnknown` | 保留 | 都不执行 | `TestUnknownCommitEntityLifecycle` |
| 提交后钩子 panic | 已提交 | nil | 保留 | 继续执行后面的 | `TestAfterCommitHookPanicDoesNotAffectCommit` |
| 提交后进程崩溃 | 已提交 | — | — | 丢失 | 没有测，业务要能补发 |
| 主备切换 | 看复制方式 | 应该是连接错误或 `ErrCommitUnknown` | — | — | **没有测** |

# 5. 修复

## P1-01 COMMIT 发出后连接断开，被当成没有提交

- **严重程度**：P1。后果是重复发放，但只有断开正好落在等 COMMIT 结果的那一小段时间里才会发生。
- **证据**：已复现，确定性的测试。
- **位置**：`dbpool/procedure.go` 的 `notCommitted`，`dbpool/sqltx.go` 的 `Commit`。
- **触发条件**：COMMIT 发出去之后 TCP 直接断开，没有收到 PostgreSQL 的 FATAL。
- **后果**：数据库已经提交，框架却返回普通错误、恢复内存、执行 AfterRollback。调用方照着重做就重复发放。
- **根因**：框架用 `pgconn.SafeToRetry(err)` 判断 COMMIT 有没有发出去。pgx 5.11.0 等结果时读到断开，先把连接标成已关闭、丢掉原来的错误，再报 `conn closed`，而这个错误固定说可以放心重试。
- **以前为什么没发现**：旧测试是杀后端，PostgreSQL 会先发 FATAL，走的是另一条路。
- **修法**：发 COMMIT 之前自己看连接还能不能用。只有那时就不能用的才算没有发出去，其余都是 `ErrCommitUnknown`。
- **测试**：`TestCommitResponseLost`、`TestPurchase`、`TestPurchaseUnderFaults`，把旧的判断放回去，都会失败。`TestNotCommitted` 里原来有一条断言写的就是错误的行为，已经改过来。
- **代价**：两次读内存里的状态，没有多余的往返。`ErrCommitUnknown` 会比以前多，多出来的正是以前判断错的。
- **影响范围**：从 `6d04e03` 开始。expservergo 现在用的 `0e284aa` 包含这个缺陷。

## P3-01 写网络时被打断，错误认不出来

- **证据**：已复现。第一次 10 分钟长跑跑到 5 分半时出现，之后用 64 MB 的参数稳定复现。
- **位置**：`dbpool/procedure.go` 的 `failed`，`dbpool/dbpool.go` 的 `Query`。
- **触发条件**：调用方取消或预算到期，正好落在往网络上写的那一刻。
- **后果**：事务照常回滚，数据没有问题。但返回的是 `i/o timeout`，调用方用 `errors.Is` 认不出 `ErrTimeout`、`context.Canceled`，到期的也没有计入 `TimedOut`。
- **根因**：读的时候被打断，pgx 会换成 ctx 的错误，写的时候不会。
- **修法**：`interrupted` 给这种错误补上 ctx 的错误，原来的错误还在里面。
- **测试**：`TestInterruptedWriteIsClassified`，去掉修复就失败。
- **顺带发现，没有改**：很大的写被打断后，pgx 最多用 15 秒在后台收尾，这段时间占着池里的一个名额。平时的请求很小，遇不到。

## P3-02 查询参数和生成代码自己的名字重名

- **证据**：已复现。其中主键列叫 `nil`、`true` 的情况是 fuzz 找到的，每次都在几秒之内。
- **触发条件**：列名是 `scan<类型名>`、`selectColumns<类型名>`、`selectTable<类型名>`、`dirty<类型名>…`、`len`、`nil`、`true`、`false`。以前生成的代码编不过，或者生成器报错要求改名。
- **修法**：所有查询的参数名都由 `paramNames` 分配，重名就加 `s`。去掉了两处专门的报错。四份 pdb.xml 重新生成没有差异。
- **测试**：`TestQueryParamsCompile`、`TestListByPKCompiles`、`TestGenerateRandom`。

## P3-03 "调用方取消"的测试靠固定时间

150ms 后取消，机器慢时还没有开始等锁。改成从 `pg_locks` 确认在排队了再取消。只改了测试。

## 新增的测试和示例

| 内容 | 平时跑多久 | 单独跑 |
|---|---|---|
| 实体生命周期的模型测试 | 60 个固定种子，约 1 秒 | `PDBGEN_MODEL_TIME=60s`，失败时用 `PDBGEN_MODEL_SEED` 复现 |
| 生成器 fuzz | 400 份固定的表结构，约 2 秒 | `-fuzz '^FuzzGenerate$'` |
| XML 解析、DDL 的 fuzz | 只跑种子 | `FuzzParseSchema`、`FuzzGenerateDDL` |
| 随机表结构建表、升级 | 40 份，约 2 秒 | — |
| [幂等购买示例](../../internal/example/purchase/purchase.go) | 约 1 秒 | — |
| 混合负载、长跑 | 2 秒 | `-bench Mixed`、`PDBGEN_SOAK=1h` |

fuzz 要加 `-fuzzminimizetime 20x`。第一次跑 `FuzzParseSchema` 没有加，40 秒只执行了 9 次，那次的"通过"不算数。

# 6. 验证和性能

## 6.1 环境

Go 1.27.4，pgx 5.11.0，PostgreSQL 18.7，pgvector 0.8.7，PgBouncer 1.24.1（transaction 模式）。数据库是一次性的容器，数据在内存盘上，和测试程序在同一台 6 核、8 GB 的机器上，容器用 4 个 CPU，机器上还有别的服务。没有连过任何已有的库。

## 6.2 测试

| 情况 | 通过 | 失败 | 跳过 |
|---|---|---|---|
| 修改前：直连；直连加 `-race` | 各 445 | 0 | 0 |
| 修改后：直连；直连加 `-race` | 各 563 | 0 | 0 |
| 修改后：经过 pgBouncer；再加 `-race` | 各 557 | 0 | 6 |

跳过的 6 项要用连接参数改默认隔离级别，pgBouncer 不接受。

| 长时间的测试 | 结果 |
|---|---|
| 模型测试 45 秒 | 2967 个种子，约 2.4 万个事务，通过 |
| 模型测试加 `-race`，5 分钟 | 22615 个种子，约 18 万个事务，通过，没有竞态 |
| `FuzzGenerate` 5 分钟 | 通过 |
| `FuzzParseSchema` 40 秒 | 约 158 万次，通过 |
| `FuzzGenerateDDL` 40 秒 | 约 22 万次，通过 |
| 带故障的长跑 10 分钟 | 226 万次成功，3321 次结果未知，2383 次连接断开，12301 次取消。资产两边相等（当时的核对漏掉"活动记录全没了"的玩家，已修，重跑见最终验收）；堆 4 到 11 MB，没有一直涨；goroutine、连接数稳定 |

过程中的失败：第一次 10 分钟长跑在 5 分半时失败，查出了 P3-01，资产没有错。购买测试第一版查 `pg_stat_activity` 等锁，事务里这个视图是缓存的，等不到，改成查 `pg_locks`。混合负载的基准第一次运行时，128 并发那一项失败，原因是试跑的唯一一次请求正好被业务拒绝，已经改了基准。

**没有做的**：PostgreSQL 16（本机没有镜像）、主备切换、真实跨机网络、1 小时以上的长跑。**不能说已经通过长期稳定性测试。**

## 6.3 混合负载

命令：`go test ./dbpool -run '^$' -bench Mixed -benchtime 3s`。登录 5%、背包 20%、战斗结算 30%、任务领取 15%、活动 10%、只读 20%。1000 个玩家，每人 50 封邮件。每项只跑一次（128 并发跑了两次，取第二次），波动大约两成。

| 延迟 | 并发 | 连接 | 玩家 | 成功/秒 | P50 | P95 | P99 | P99.9 | 锁忙 |
|---|---|---|---|---|---|---|---|---|---|
| 约 0 | 1 | 50 | 均匀 | 977 | 1.1ms | 1.5ms | 1.7ms | 2.1ms | 0 |
| 约 0 | 16 | 50 | 均匀 | 8801 | 1.6ms | 3.9ms | 5.8ms | 10ms | 1% |
| 约 0 | 64 | 50 | 均匀 | 7011 | 8.2ms | 17ms | 23ms | 65ms | 3% |
| 约 0 | 128 | 50 | 均匀 | 10184 | 11ms | 19ms | 24ms | 51ms | 3% |
| 约 0 | 64 | 10 | 均匀 | 7412 | 8.0ms | 12ms | 14ms | 18ms | 1% |
| 约 0 | 64 | 50 | 热点 | 8388 | 3.0ms | 11ms | 15ms | 25ms | 59% |
| 1ms | 1 | 50 | 均匀 | 152 | 7.4ms | 9.2ms | 9.4ms | 9.5ms | 0 |
| 1ms | 64 | 50 | 均匀 | 4017 | 16ms | 25ms | 31ms | 65ms | 3% |
| 1ms | 64 | 10 | 均匀 | 1281 | 48ms | 55ms | 57ms | 59ms | 1% |
| 1ms | 64 | 50 | 热点 | 4067 | 7.2ms | 16ms | 19ms | 43ms | 59% |

- 均匀的负载，平均每个 Procedure（包括锁忙和被业务拒绝的）4.8 到 4.9 次交互、5.1 到 5.4 条 SQL，分配约 170 次、15 KB。每个请求约 330 到 680 字节 WAL。经过延迟代理的几项内存分配多出很多，是代理的缓冲区。
- **瓶颈**：有网络延迟时是连接数。10 条连接、每个事务占着连接约 7ms，上限约 1400 次/秒，实测 1281。所以连接数要按"每秒事务数 × 事务耗时"来定，减少往返比加机器有用。没有延迟时是 CPU。
- 热点是八成请求落在 5 个玩家上。锁忙的直接返回，不占着连接排队，但仍然要用连接、CPU 和两次往返，别的玩家会受多大影响当时没有单独量，数字见最终验收。表里的延迟只算成功的那一次调用，不含锁忙之后的重试。
- 已有的往返次数都没有变，`TestRoundTrips` 逐项核对：空事务 2 次，持锁读改写 4 次，`InsertAll` 3 次。
- **这些数字不是生产容量**：数据库和客户端抢同样的 CPU，写盘在内存里。要定容量，用生产规格的机器、真实的数据量重跑，同时看数据库的 CPU、IO 和锁等待。GC、数据库的资源占用这次没有测。

长跑的做法：发版前 1 小时，大改之后 24 小时，第一次上线前 72 小时。`PDBGEN_REQUIRE_DB=1 PDBGEN_SOAK=1h go test ./dbpool -run TestSoak -count=1 -timeout 65m -v`，换时长时 `-timeout` 跟着改，比时长多 5 分钟（24 小时写 `24h5m`）。不加 `-count=1` 时，同样的命令跑第二遍只会给出上次的结果。看堆、goroutine、连接数有没有一直涨，成功数有没有越来越慢；资产每隔一段和最后自动核对。

## 6.4 可观测性

| 线上的问题 | 现在怎么看 | 够不够 |
|---|---|---|
| 事务变慢了 | `ProcedureTime` | 够 |
| 是不是在等锁 | `LockTime`、`Busy` | 够 |
| 是不是连接不够 | `Pool` 的等待时间 | 够 |
| 哪条 SQL 慢 | `slowSQLMs` 的日志 | 够 |
| 是不是在循环里逐条查 | `DBCalls`、`slow procedure` 日志 | 够 |
| 有没有结果未知的提交 | `Unknown`，不为 0 就要告警 | 够 |
| 是哪个接口、哪个玩家 | 日志带着 ctx，由应用的 handler 取 | 业务要接 |
| 失败具体是什么错误 | 返回的错误，业务按错误分类计数 | 业务要接 |
| 数据库自己忙不忙 | `pg_stat_statements`、`pg_stat_activity` | 归运维 |

不加指标。玩家 ID 不能当指标的标签，数量太多。日志里默认没有参数。

# 7. 业务架构

## 7.1 谁负责什么

| | 负责 |
|---|---|
| 框架 | 事务边界、锁和行的归属、一行一个对象、落库、内存恢复、提交结果的分类 |
| 业务 | 请求 ID 和重复请求的处理、校验、`ErrCommitUnknown` 之后的重试、跨玩家的流程、钩子丢了怎么补 |
| 数据库 | 唯一约束、持久化。余额不能为负这类规则，建议人工加 CHECK 约束兜底 |
| 运维 | 角色级的 `statement_timeout`、主备和备份、执行 DDL、清旧分区 |
| 监控 | 导出 `ReadStats`，对 `Unknown`、`Busy` 比例、连接等待告警 |

| 业务不变量 | 锁 | 兜底 |
|---|---|---|
| 余额和道具守恒 | uid 的锁，同一个事务里改 | 定期对账 |
| 一个请求最多成功一次 | uid 的锁，先查订单 | 唯一索引 (uid, request_id) |
| 一个活动一个玩家一条记录 | uid 的锁 | 唯一索引 (uid, act_id) |
| 全服的配置和邮件 | 没有，`lock="none"` | 只由一个后台入口修改 |

## 7.2 涉及几个玩家、需要可靠通知时

| 做法 | 适合 | 代价 |
|---|---|---|
| 给对方插入一行（邮件），对方自己领取 | 送礼、发奖。现在就能用，**推荐** | 对方要领取才到账 |
| 分成两个事务，中间状态落库 | 交易 | 业务要处理做到一半的情况 |
| 一个事务按固定顺序拿几把锁 | 必须同时生效的 | 要改框架，占着锁的时间更长。**没有需求，不做** |
| 事务里写一张待发送的表，后台发送 | 通知不能丢 | 业务加一张表和一个任务。框架不做 |

AfterCommit 不可靠：提交后进程崩溃就不会执行。不能丢的事不要只放在钩子里。

## 7.3 用错了什么时候发现

| 什么时候 | 例子 |
|---|---|
| 编译 | Select 链写错；分区表的查询没有给范围 |
| 生成 | 表没有写 `lock`；不支持的类型、主键；`pdb.xml` 写错 |
| 运行时 panic | 改别人的行、事务外的对象、副本、删除了的对象；事务外查询 |
| 返回错误 | 嵌套事务；行被改过；提交结果未知 |
| 只靠文档 | 忘了 `Insert`；不处理 `ErrCommitUnknown`；`lock="none"` 的并发修改；手写 SQL |

不重构 API。最后一类里最危险的是 `ErrCommitUnknown`，所以做成了购买示例。

## 7.4 哪些复杂度留着

| 结论 | 机制 |
|---|---|
| 必须保留 | 身份表、快照恢复、提交结果的分类、咨询锁、写明隔离级别 |
| 值得保留 | 锁归属的检查、条件列的检查、Select 链、批量插入和查询、参数名分配、严格的 XML 解析 |
| 可以简化 | 没有值得专门去改的 |
| 建议删除 | 没有 |
| 暂时不做 | 一个事务几把锁、部分回滚、自动重试 |
| 靠文档约束 | 手写 SQL、`lock="none"` 的表 |

## 7.5 改表结构的风险

| 操作 | genddl 怎么做 | 风险 | 正确做法 |
|---|---|---|---|
| 加表 | 生成 | 低 | 先执行 DDL 再更新服务 |
| 加列 | `NOT NULL DEFAULT` | 低，要短暂锁表 | 先设 `lock_timeout` |
| 改列名 | 当成加列，写一段警告 | **高**：新列全是默认值 | 人工 `RENAME COLUMN` |
| 改类型、可空改 NOT NULL | 报错 | 高，可能重写整张表 | 加新列，迁移数据，再换过去 |
| 加普通索引 | 生成，注明会挡住写入 | 大表高 | 单独执行 `CREATE INDEX CONCURRENTLY` |
| 加唯一索引 | 同上 | 有重复数据时失败，整个事务回滚 | 先查重复 |
| 改索引、主键 | 报错 | 高 | 人工处理 |
| 删表、删列 | 不生成 | — | 先更新服务，再人工删 |
| 改分区周期 | 从下一个分区开始用新周期 | 低 | — |

现有的校验和注释够用，不做迁移平台。

# 8. 接下来

| 什么时候 | 做什么 |
|---|---|
| 立即 | 合并 P1-01，升级 expservergo；检查它的写请求能不能安全地重试 |
| 近期 | 角色上设 `statement_timeout`；`Unknown` 告警；在上线用的 PostgreSQL 版本上跑一遍全部测试；1 小时以上的长跑 |
| 上线前 | 主备切换演练；用生产规格的机器压测 |
| 有需求再做 | 一个事务几把锁、向量索引、按月分区 |
| 有生产数据再做 | 任何性能优化、新的指标 |
| 不做 | 二级缓存、异步落库、惰性加载、通用预加载、自动重试、分布式事务、迁移平台、多种数据库 |

# 9. 代码变化

相对 `9625ee3`，包含上一轮还没有提交的收尾修复：

| | 增 | 删 |
|---|---|---|
| 运行时（`dbpool`） | 24 | 3 |
| 生成器（`gen/bean`） | 62 | 45 |
| 改动的测试 | 214 | 131 |
| 新增的测试和测试工具 | 1845 | — |
| 购买示例（`purchase.go`、`pdb.xml`） | 158 | — |
| 示例的生成代码 | 1331 | — |

没有新的 API、配置和依赖。

生产代码的改动小，值得。测试约两千行，维护成本是真实的：模型测试要跟着运行时的约定一起改。留着它，是因为以后改事务代码时，它比逐条的用例更能发现漏掉的情况。
