# 框架正确性审查与生产稳定性改造

状态：已完成
开始：2026-12-23　分支：feat/require-lock

## 1. 审查基线

- 提交 `7237a7b`；Go 1.27.4，pgx v5.11.0，PostgreSQL 18.7，pgvector 0.8.7。
- 数据库是一次性容器（tmpfs，用完删除），测试程序在容器里跑，不碰共用的本地库。
- 修改前：`go build` / `go vet` 干净；连库全量 269 过、0 失败、0 跳过；`-race` 同样 269 过。
- 修改后：连库全量 343 过、0 失败、0 跳过；`-race` 同样 343 过。race 没报只说明 Go 内存访问没有竞争，不证明数据库层的并发语义。

## 2. 问题清单

| 编号 | 优先级 | 问题 | 证据 | 影响 | 状态 |
|---|---|---|---|---|---|
| 1 | P0 | 预算到期、调用方取消之后仍然提交 | 实际测试复现 | 调用方以为失败，数据已经写入 | 已修 |
| 2 | P0 | 删除的实体提交后变回"新对象"，能再改、再插入 | 实际测试复现 | 删掉的行带着旧数据复活 | 已修 |
| 3 | P0 | 同一行再查一次，返回的是第一次的旧值 | 实际测试复现 | 结果不满足查询条件；按旧值写回，盖掉别人的修改 | 已修 |
| 4 | P1 | COMMIT 时的延迟约束、串行化失败被当成"结果不确定" | 实际测试复现 | 内存不恢复、不跑 AfterRollback，调用方不敢重试 | 已修 |
| 5 | P1 | 事务结束后它的 ctx 还能用 | 实际测试复现 | 注册的钩子、登记的修改静默丢失 | 已修 |
| 6 | P1 | `Query` 回调超时后返回成功 | 实际测试复现 | 预算形同虚设 | 已修 |
| 7 | P1 | 示例的玩家表写了 `lock="none"` | 静态源码确认 | 照抄的人会静默丢更新 | 已修 |
| 8 | P1 | genbean 覆盖同名的手写文件 | 实际测试复现 | 丢代码 | 已修 |
| 9 | P1 | genddl 的校验比 genbean 少：17 种写错的 schema 只拦下 5 种 | 实际测试复现 | 错的 schema 先建进库里 | 已修 |
| 10 | P1 | 给已有的表加自增：重复输出 `ADD GENERATED`；序列从头开始，撞已有主键 | 实际测试复现 | DDL 执行失败，或者上线后 `Insert` 报 23505 | 已修 |
| 11 | P1 | 索引核对不全：INVALID、非 btree、DESC、别的表上的同名索引都当成匹配；有手写表达式索引时 genddl 整个失败 | 实际测试复现 | 以为有索引（甚至唯一约束），其实没有 | 已修 |
| 12 | P1 | 慢 SQL、失败 SQL 的日志带参数原文 | 静态源码确认 | token、聊天内容进线上日志 | 已修 |
| 13 | P2 | 钩子的耗时、panic 没有统计 | 静态源码确认 | 请求慢在钩子里时看不出来 | 已修 |
| 14 | P2 | 大表 DDL 的锁没有提示 | 静态源码确认 | 上线时堵住读写 | 已补提示和文档 |
| 15 | — | `AfterCommit` 可能丢 | 已知设计限制 | 进程退出时丢通知 | 写进文档；可靠投递归业务 |
| 16 | — | `lock="none"` 的表后写覆盖先写 | 已知设计限制 | 同左 | 写进文档 |
| 17 | — | 应该改用 REPEATABLE READ | 经验证不成立 | 等到锁之后读到等锁前的旧值，再写就报串行化失败 | 不改 |
| 18 | — | 快照、flush 扫描、`CheckPredicate` 遍历是性能瓶颈 | 经验证不成立 | 每行约 0.3µs | 不改 |
| 19 | — | 生成文件要用临时文件加原子替换 | 条件性架构风险 | 写到一半断电会留下半个文件 | 不做：产物在 git 里，重跑即恢复 |
| 20 | P2 | float 列存了 NaN 时，再次查到会被当成"值变了" | 静态源码确认，没有复现 | 没改过的对象多一次刷新；改过的误报 `ErrRowChanged` | 未修，见第 5 节 |

## 3. 详细分析

**1、6 预算和取消**（`dbpool/procedure.go:164`、`:170`，`dbpool/dbpool.go:287`）
触发：`fn` 没理会 ctx 到期就返回 nil，之后又没有要 flush 的修改（只 `Insert` 过也算）。根因：只靠下一条 SQL 报错来发现到期，而 COMMIT 特意不受 ctx 影响。修法：`fn` 返回后、flush 后各看一次 `ctx.Err()`。协作式检查，不打断 `fn`；`fn` 自己的错误优先返回。COMMIT 发出之后仍然不受取消影响。
测试：`TestExpiredBudget*`、`TestCallerCancelBeforeCommit`、`TestTimeoutDuringFlush`、`TestCommitIgnoresCancellationAfterCommitDecision`、`TestExpiredQueryBudget`。

**2 删除的实体**（`gen/bean/template.go:80`、`:165`）
根因：`FlushDone` 把 `loaded` / `deleted` 一起清掉，对象看起来和 `NewXxx()` 一样，但还带着旧主键。修法：`FlushDone` 只清脏位；`SetXxx` 遇到已标记删除的对象 panic。回滚照旧恢复成未删除。
迁移：重新生成；"删了再改"的代码会 panic，它以前的修改本来也不会落库。
测试：`TestDeletedEntity*`、`TestPendingDeleteEntityMutation`、`TestInsertThenDelete*`。

**3 身份表**（`dbpool/transaction.go:90`）
触发：READ COMMITTED 下两次查询之间，别的事务提交了对同一行的修改。根因：命中身份表时直接丢掉新扫描的行。修法：没改过就换成新值，指针不变；改过就返回 `ErrRowChanged` 回滚。考虑过的其他方案：一律返回旧值并写进文档（结果不满足查询条件）、一律覆盖（丢本事务的修改）、REPEATABLE READ（第 17 条）。
测试：`TestIdentityMapAfterExternalUpdate`、`TestDirtyRecordNotOverwritten`、`TestQueryResultMatchesPredicate`、`TestForeignRecordReadConsistency`。

**4 COMMIT 的结果**（`dbpool/procedure.go:226`）
确定没有提交的只认三种：COMMIT 被当成 ROLLBACK、PostgreSQL 报 `ERROR`、COMMIT 没有发出去。`FATAL` 和代理报的错仍然是不确定。
测试：`TestCommitDeferredConstraintFailure`、`TestCommitSerializationFailure`、`TestCommitConnectionLost`、`TestNotCommitted`。

**5 结束后的 ctx**（`dbctx/context.go:109`）
事务加一个 `ended` 标志，取事务时检查，已经结束就 panic。标志是普通字段：漏到别的 goroutine 里时 `-race` 能报出来。
测试：`TestExpiredTransactionContext`、`TestHookWithOuterContext`。

**8 手写文件**（`gen/bean/output.go`）
先检查全部目标文件，有一个是手写的就报错，一个都不写。
测试：`TestGeneratorRejectsNonGeneratedFile`（同时检查没有写别的文件、手写内容不变）；内容没变不重写、不碰其他手写文件由原有的 `TestWriteFiles` 覆盖，没有另起名字重复写。

**9 公共校验**（`readxml/check.go`）
两个生成器共用 `readxml.Check`，只和 Go 代码有关的留在 genbean。一次报全，带文件、行号、表名、列名。测试：`TestCheck`、`TestGenerateRejectsBadSchema`。

**10 identity**（`gen/ddl/main.go`）

| 情况 | 结果 |
|---|---|
| 没有主键，字段没有 identity | 加 identity 和主键 |
| 没有主键，字段已有 identity | 只加主键 |
| 有主键，没有 identity | 只加 identity |
| 表里已有数据 | 序列接到最大的主键后面，保持 `start` / `step` |
| 字段带 DEFAULT | 报错，人工去掉 |
| 序列起始值和数据冲突 | 同"已有数据" |
| 表里没有主键列 | 报错，人工加列、编号 |
| 重复执行 | 无事可做 |

主键值重复要到执行时才报，整个事务回滚。测试：`TestAddIdentityToExistingTable`、`TestExistingPrimaryKeyColumn`。

**11 索引**（`gen/ddl/main.go`）
内省改读 `pg_get_indexdef`，和 genddl 自己会建的写法整个比，只放过末尾的 `WITH (...)`。没写进 pdb.xml 的索引不管。`indisready` 没有单独判断：它为 false 时 `indisvalid` 也是 false。测试：`TestInvalidIndexDetection`。

**12 日志**（`dbpool/logger.go:151`）
只有 `showSQL` 才带参数；只配 `slowSQLMs` 时记模板。没有加新配置项，也没有恢复按列标 `sensitive` 的做法：漏标一列就泄漏，不如默认不记。单条 8 KB、一个 Batch 50 条封顶。代价：线上的慢 SQL 不能直接粘去 psql 跑。
剩下的敏感信息：PostgreSQL 的错误原文偶尔带出错的值；手写 SQL 里拼进去的字面量。测试：`TestLogHidesArguments`。

**13 统计**：加了 `HookTime`、`HookPanics`。没有加登记实体数、脏实体数、Batch 语句数：排查慢请求用现有的几项已经能分清是等锁、等连接、SQL 还是钩子，等真有一次用得上再加。连接池等待用 pgxpool 的；锁冲突率、超时、结果不确定的次数已经有了。

## 4. 性能

同一个容器里新旧程序交替跑 3 轮，每项 0.25 秒，取中位数。

| 项目 | 修改前 | 修改后 |
|---|---|---|
| 最小的 Procedure | 0.76ms，76 次分配 | 0.77ms，76 次 |
| 加 try 锁 | 0.99ms，90 次 | 0.97ms，90 次 |
| 客户端开销，10 行全改 | 3.28µs | 3.37µs |
| 客户端开销，100 行全改 | 30.0µs | 32.3µs |
| 客户端开销，1000 行全改 | 381µs，653 KB | 387µs，684 KB |
| 1000 个玩家并发 | 12508 次/秒，P50 1.14ms，P99 3.7ms | 12177 次/秒，P50 1.19ms，P99 4.1ms |
| 抢同一个玩家 | 96% 返回忙，P50 0.46ms | 96%，P50 0.43ms |

- 连库的差别在波动范围内。客户端开销多 2% ～ 10%，内存多约 5%（快照多一个标志）。
- 并发测试的内存分配里，`AddCachedRecord` 占 17%，pgx 监视 ctx 占 30%。没有值得改的热点。
- `SelectByUid(...).WhereConfId(">", ...).OrderByConfId().Limit(5)` 在 10 万行上用得上索引：Index Scan 加 Incremental Sort。
- 库和客户端挤在 4 个 CPU 上，这些数字不能当成线上容量。没有测：多个服务实例共享一个 PG、真实网络延迟下的压测。

## 5. 剩余风险

- `lock="none"` 的表：改过之后没有再查到同一行，就发现不了并发修改。
- `Query` 的服务端兜底要靠角色级 `statement_timeout`，由部署设置。
- `AfterCommit` 会丢；不同事务的钩子没有先后保证。
- float 列存了 NaN 时会误报 `ErrRowChanged`（NaN 不等于自己）。没有修：现在用到的表里没有这种值，真要存 NaN 时再处理。
- 直接用 `dbctx.Transaction` 接口的代码（自己写的假事务）要跟着改签名。
- 只在 PG 18 上验证过，其他版本没有跑。

## 6. 架构评价

| 设计 | 解决什么 | 代价和隐含的假设 | 结论 |
|---|---|---|---|
| Procedure / Transaction / SQLTx 三层 | 边界、工作集、SQL 分开 | 两个文件约 350 行，读得完 | 保留 |
| 整条快照恢复内存 | 失败后对象能重用 | 每行一次结构体拷贝；假设实体只有值字段 | 保留 |
| 身份表 | 同一行两个对象互相覆盖 | 假设同一行只被再查到时才需要核对，见第 3 条 | 保留 |
| uint64 脏位 | 只更新改过的列 | 最多 64 列，超了生成时报错 | 保留 |
| panic + abort 传错误 | 业务不用逐个检查 SQL 错误 | 回调里不能随便 `recover` | 保留 |
| 类型状态的 Select 链 | 写错的查询编译不过 | 生成代码变多；expservergo 的业务代码还没用到 | 保留，不再扩展 |
| XML 配置 | 表和代码一个来源 | 自己写的解析和校验约 740 行 | 保留；校验已合并 |
| 运行时建分区 | 分区随时间变，不属于表结构 | 要有人定期调；expservergo 仍用手写的分区表 | 保留，不再扩展 |
| pgvector 列 | 向量和业务数据同一个事务 | 只写不读，查询手写，运行时代码 25 行 | 保留 |
| 多库句柄和 DBName | 连错库当场失败 | 每次取事务比较一个字符串 | 保留 |
| 自己写的 Histogram | 不依赖监控库 | 39 行，桶固定 | 保留 |
| SQL 日志的参数格式化 | 直接粘到 psql | 参数进日志，现在只在 `showSQL` 时 | 已改 |

- **架构合理性**：约束（一次请求一个事务、一把锁）和目标场景对得上，层次清楚。
- **事务正确性**：改之前有真问题，1 到 4 都会造成数据或判断错误；现在提交前后的每种结局都有连库测试。
- **并发一致性**：依赖"改谁的行就持有谁的锁"，有 `lock` 声明兜着；`lock="none"` 是缺口，靠业务。
- **代码生成**：校验统一、不覆盖手写文件；genddl 只增不改，不能确定的报错。
- **可维护性**：核心运行时不大；`gen/ddl/main.go` 836 行是最大的文件，暂时不拆。
- **性能**：客户端开销远小于一次网络往返，没有优化的必要。
- **可观测性**：够判断慢在哪、失败属于哪一类；没有按业务区分的指标，要业务自己加。
- **生产成熟度**：可以用于线上；上线前要设角色级超时、只配 `slowSQLMs`、给 `Unknown` 设告警。没有经过多实例压测。
- **过度设计**：Select 链、分区、多库句柄走在需求前面，写得克制，不必删，但不要再往上加。

## 7. 兼容性和变更

用 expservergo 的提交版本（业务代码不改，换成这一版框架并重新生成）验证：编译、vet 通过；集成测试 169 过、0 失败，和旧框架一样。单元测试有 `TestCommentsHaveNoHistory`、`TestCallEventsLoggedInOnePlace` 两个失败，旧框架下也失败，原因是临时检出没有 git 目录（`git ls-files` 报错）。

- 新增：`readxml/check.go`（公共校验）和测试；`dbpool/lifecycle_test.go`（事务边界、身份表的测试）；`gen/ddl/existing_test.go`（对照已有库的测试）；这份报告。
- 修改：`dbctx/context.go`、`dbpool/{transaction,procedure,dbpool,logger}.go`、`gen/bean/{main,output,template}.go`、`gen/ddl/main.go`、`readxml/partition.go`、`pdb.xml`，以及对应的测试。
- 重新生成：`ptable/`、`dbpool/testdata/vector/ptable/`。`dbpool/testdata/partition` 重新生成后没有变化。
- 文档：`README.md`、`CLAUDE.md`、`docs/design.md`。
- 删除的文件：没有。
- 改过断言的旧测试：`TestRedEnvelopeDeleteFlush` 断言的正是第 2 条的错误行为；13 个测试改成持有 uid 锁，断言没动；`TestRollbackRestoresMultipleCachedRecords` 改成同一个玩家的两行；`readxml/parse_test.go` 跟着 `pdb.xml` 改了 `lock` 的期望值。
