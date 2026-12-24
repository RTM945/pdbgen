# pdbgen 设计说明

这份文档记录 pdbgen 的**运行时语义和设计决策**——那些光看代码看不出来、但写业务代码时必须遵守的东西。和 `CLAUDE.md` 的分工：`CLAUDE.md` 讲怎么改这个仓库（命令、生成链路、注意点），这里讲框架对使用者的承诺。

改动运行时的语义时要同时改这里，并在下面的"变更记录"里留痕。

---

## 1. 定位

pdbgen 是面向游戏服务端的 PostgreSQL 数据访问框架：`pdb.xml` 定义表结构，生成器产出建表/迁移 SQL 和一套 Go 代码。它不做通用 ORM 的权衡——约束条件很明确：

- 一次事务服务一个请求，事务入口挂咨询锁，同一把锁的请求天然串行；
- 表都是窄表，一次请求涉及的改动少；
- 宁可让约束显式（panic、报错），也不做隐式兜底。

在这三个前提下，框架选择了"脏标记 + 事务工作集 + 身份表"的组合，而不是 SQL 构建器或 ActiveRecord。

和 goxdb 的分工：pdbgen 以 PostgreSQL 为准，适合需要 SQL 查询、逐事务持久的数据（账号、订单、邮件）；goxdb 的数据在进程内存里、周期性写盘，适合高频读写的游戏状态（背包、任务、角色属性）。两者可以在一个服务里共存。

### 1.1 技术选型

| 部分 | 选择 | 理由 |
|---|---|---|
| 驱动 | pgx v5（pgxpool） | 原生协议，有 Batch（一次往返发多条语句，flush 靠它）、能感知 ctx 的取消和期限、`*pgconn.PgError` 带 SQLSTATE。`database/sql` 没有 Batch，还多一层抽象。 |
| 连接 | 默认直连，兼容 pgBouncer 的事务池：`QueryExecModeExec` | pgxpool 已经是长连接复用，连接数不够时才需要在前面加 pgBouncer（[pgbouncer.md](pgbouncer.md)），代码不用改。事务池下同一个客户端的两个事务可能落在不同的服务端连接上，缓存的 prepared statement 用不了，所以每条语句走 extended protocol、不缓存。`SET LOCAL` 和事务级咨询锁都随事务结束，经过事务池也安全；连接级的 `SET` 和会话锁不能用。 |
| 串行 | 请求开头拿 uid 的事务级咨询锁 | 玩家的请求天然按 uid 串行。`SELECT ... FOR UPDATE` 要先知道锁哪些行，行还不存在时锁不住（两个请求同时插入）；咨询锁不依赖行在不在。try 版本把"玩家忙"变成立即返回的信号，不占着连接排队；GM / RPC 用阻塞版，等待受 `lock_timeout` 限制。 |
| 锁的归属 | 表上声明 `lock` 列，登记时核对（2.8） | 把"改哪个玩家的行就持有哪个玩家的锁"变成约束。乐观锁（version 列）也能发现丢更新，但只在真的并发撞上时报，还要给每张表加列；登记时核对不改表结构，单线程的测试就能抓到。 |
| 写入 | 脏位 + 提交前合并成一个 Batch，只 UPDATE 改过的列 | 一个请求改的行少、表都是窄表：一次往返写完，UPDATE 不带没改的列，也就不会覆盖别的请求改的列。不要 ORM 的关联和懒加载。 |
| 同一行一个对象 | 事务级身份表 | 同一行有两个对象时，两条 UPDATE 各写各的绝对值，后写的静默覆盖先写的（2.1）。 |
| 失败恢复 | 整条结构体快照（memento） | 生成的实体只有值字段，快照就是一次结构体拷贝；业务从来不需要字段级、部分的回滚（[design-procedure-transaction.md](design-procedure-transaction.md) 第 6 节）。 |
| 错误传播 | 回调里 panic，事务边界变成返回值（2.4） | 业务不用逐个检查 SQL 错误，调用方又能拿到可以分类的 error。同 goxdb 的内部 `abort`。 |
| 重试 | 不自动重试 | try 锁拿不到是业务信号；自动重跑要求 `fn` 幂等，还要定义每次尝试的钩子语义（变更记录 2026-10-20）。 |
| 生成 | pdb.xml + text/template + gofmt | 表结构和 Go 代码只有一个来源，写法和 xdb.xml 相近；生成的是普通 Go 代码，运行时没有反射。 |
| 日志 | `log/slog` | 标准库，handler 由应用决定，和 goxdb 一致。 |

### 1.2 开销

`go test ./dbpool ./internal/example/ptable -run '^$' -bench . -benchmem`，测试程序和 PostgreSQL 18.7 在同一台机器的同一个容器里（4 个 CPU，一次往返约 0.2ms）。换一台机器只有相对关系和分配数有参考价值：分配是客户端的开销，和库无关；线上的耗时主要由往返次数乘以网络延迟决定。

| 场景 | 往返 | 耗时 | 分配 |
|---|---|---|---|
| 最小的 Procedure：BEGIN（带 SET LOCAL）、`GetById`、`SetStartAt`、flush 一条 UPDATE、COMMIT（`BenchmarkProcedureGetSet/showSQL=false`） | 4 | 约 0.75ms | 75 次，4.7 KB |
| 同上，`showSQL` 打开但 handler 只收 Error | 4 | 约 0.78ms | 83 次 |
| 同上，先拿 uid 的 try 锁（玩家请求的写法；加锁和 BEGIN 一起发） | 4 | 约 0.79ms | 88 次 |
| 持锁的 Procedure 里读 100 / 1000 行（`BenchmarkRows`） | 3 | 约 0.62 / 1.1ms | 394 / 3128 次，61 / 742 KB |
| 同上，读 100 行再全部改掉 | 4 | 约 2.2ms | 1350 次，148 KB |
| 同上，同一行 `GetById` 100 次（只有第一次查库） | 3 | 约 0.6ms | 71 次 |
| 同上，逐条插入 10 行再回滚（每行一次往返） | 12 | 约 2.6ms | 203 次 |
| 同上，`InsertAll` 10 / 100 / 1000 行再回滚（`BenchmarkRTT`） | 3 | 约 0.84 / 2.3 / 18ms | 230 / 1520 / 14200 次，24 / 236 / 2530 KB |
| 同上，`ListByIds` 读 5 / 50 行再全部改掉 | 4 | 约 0.96 / 1.9ms | 178 / 900 次 |
| 事务的客户端开销，不连库（`BenchmarkTransaction`）：登记 1 / 10 / 100 / 1000 行，全部改过 | — | 0.65 / 3.5 / 33 / 390µs | 15 / 76 / 547 / 5823 次 |
| 同上，1000 行都没改 | — | 约 290µs | 2058 次，513 KB |
| SQL 日志格式化一条语句（`BenchmarkFormatSQL`，只有这一级别会输出时才做） | — | 约 470ns | 6 次 |
| 实体改一列、拼 UPDATE、清脏位（`BenchmarkSetAndFlush`） | — | 约 130ns | 4 次 |
| 写回同样的值（不置脏位） | — | 约 1.5ns | 0 |

`BenchmarkRequests` 是几个 goroutine 不停地发玩家请求（try 锁、读一行、改一行），只数提交成功的：1000 个玩家时 16 个 goroutine 约 12000 次/秒（P50 1.2ms、P99 4.6ms），128 个约 17000 次/秒（P50 6.6ms、P99 15ms）；都抢同一个玩家时 97% 以上立即返回"忙"。这是库和客户端挤在 4 个 CPU 上的数字，不能当成线上的容量。

- 登记、快照、扫描脏记录的开销和行数成正比，每行约 0.3µs、0.5 KB：一次请求碰几十行时不到一次往返的零头。`GetAll` 几万行会有几十 MB 的快照，所以只用在小表上。
- 有一部分分配是 COMMIT 的上限（第 3 节）：一个带期限的 ctx，以及 pgx 为可取消的 ctx 起的 watcher。配了 `transactionTimeout` 的服务，每条语句本来就带这份开销。直接给底层连接设 deadline 可以省掉它，但 pgxpool 的 `Commit` 在内部就把连接还回池里，事后再清 deadline 会和下一个借到这条连接的请求冲突，所以没有这样做。
- 级别不输出时 SQL 日志不格式化。
- `BenchmarkRTT` 在测试程序和 PostgreSQL 之间加上 0.2～5ms 的延迟，跑各种写法：耗时基本等于往返次数乘以延迟。往返 1ms 时，持锁读改一行是 4 次往返、约 6ms；逐条插入 100 行约 150ms，`InsertAll` 约 6ms。
- 想降低延迟就减少往返：BEGIN 和加锁合并成一次（第 3 节）；同一个事务里按主键再查走身份表、不发 SELECT（2.1）；所有修改在提交前合并成一个 Batch；循环里逐个查、逐条插的换成 `ListByIds`、`batch="true"` 的查询、`InsertAll`（第 4 节）。最少是 4 次：BEGIN 加锁、SELECT、flush、COMMIT。flush 和 COMMIT 不合并：要先核对每条 UPDATE 命中了行、ctx 没有到期，才能提交。

## 2. 核心不变量

后面各节的结论，改代码时逐条对照：

1. 一次 `Procedure` 就是一次业务事务，不嵌套（3.1）。
2. 事务里同一行只有一个对象（2.1）。
3. 事务结束后，它的实体不能再改，它的 ctx 不能再用（2.7）。
4. 标记了删除的实体不能再改、不能再插入（2.7）。
5. 查询返回的对象是这次查到的值，加上本事务自己的修改；两者冲突时报错，不静默覆盖（2.2）。
6. 改玩家的行必须持有它的锁（2.8）。
7. 发出 COMMIT 之前，已经到期、已经取消的 ctx 一定导致回滚（第 3 节）。
8. COMMIT 的结果分三种：成功、确定没有提交、不确定（第 3 节）。
9. 结果不确定时，两种钩子都不执行（3.2）。
10. 一个事务和它的实体只能在一个 goroutine 里用，框架不加锁（2.7）。
11. `AfterCommit` 不保证送达（3.2）。
12. 框架不自动重试，也不保证业务幂等（3.1）。

### 2.1 一次事务里，同一行只有一个缓存记录

`dbctx.GetOrAddCachedRecord` 在事务内按 `(TableName(), Identity())` 解析记录：

- 命中时返回已有对象，**丢弃**这次新扫描出来的对象；库里的值变了时怎么办见 2.2；
- 未命中时把它放进事务缓存并返回；
- 在 `dbpool.Query` 里查询没有 Transaction，直接返回扫描出来的对象，并把它标记为脱离事务（见 2.7）。

这对应 xdb 的两步：`Transaction.getCachedTRecord` 命中就直接用，未命中再 `addCachedTRecord`；生成的实体相当于 xdb 的 `TRecord`。

所以同一个事务里：

```go
a := UserRedEnvelopeTable.GetByUidActId(ctx, uid, actId)
b := UserRedEnvelopeTable.GetById(ctx, a.Id())
// a == b，是同一个指针
a.SetTodayCount(11)
b.SetTotal(42)
// 提交时只有一条 UPDATE: SET today_count=11, total=42 WHERE id=...
```

`GetById` 在事务里会先查身份表：命中就直接返回，**不再发 SELECT**，也就不会读到事务未 flush 的旧值。唯一索引查询（`GetByUidActId` 等）仍会先查询，因为身份表按主键索引；查回来后再解析成已有对象。

### 2.2 身份表的边界

- 触发时机是**扫描完成后、返回给业务前**；`QueryOne` / `QueryList` 都会走这一步。
- 命中判断只看 `(表名, 主键)`，**不看对象脏不脏**。
- **再次查到同一行、库里的值和上次读到的不一样时**（READ COMMITTED 下每条语句都读最新提交的值，别的事务可能刚改过；也可能是本事务手写的 SQL 改的）：
  - 对象没改过 → 换成新值，指针不变，返回的行仍然满足查询条件。这一行换了主人时，锁的归属也重新核对（2.8）。
  - 对象改过 → 返回 `dbpool.ErrRowChanged`，整个事务回滚：修改是按旧值算的，写回去会盖掉别人的。
  - 业务在回调里 `recover` 了 `ErrRowChanged` 也不能提交：事务记着它，回调返回后照样回滚。
  - 本事务插入的行：没改过就换成库里的值，改过的不比较。标记了删除的行不比较。
  - `GetById` 命中身份表时不查库，也就不比较：拿到的是上次读到的值。
  - 正常持锁改的行别人改不了，遇不到；会遇到的是 `lock="none"` 的表和绕过锁的手写 SQL。只有**再查一次**才会发现，没再查时后提交的照样覆盖先提交的（第 5 节）。
- 不用 REPEATABLE READ 代替它：快照在事务的第一条语句就定了，也就是拿锁那条；等到锁之后读到的是等锁之前的旧值，再写就报串行化失败。
- 同一个指针重复登记只算一次，不会重复进 flush 列表。
- `Identity() == 0` 的对象（自增主键还没回填、还没 `Insert`）没有身份，不进身份表；`Insert` 回填主键后会再登记一次。
- 所以**库里不能有主键是 0 的行**：查到、插入得到这样的行时返回 `dbctx.ErrZeroID`，整个事务回滚。自增从 1 开始往上走，不会产生 0；只有 `COPY`、`OVERRIDING SYSTEM VALUE`、触发器会。负数的主键没有问题。修法：`UPDATE t SET id = DEFAULT WHERE id = 0`，别的表里引用它的列一起改。分区表没有身份，不受影响。
- **插入后对象里是业务设的值**：`Insert` 只从库里拿回主键，其余的列不读回来。INSERT 总是给出 `pdb.xml` 里的每一列，所以列的 `DEFAULT` 用不上。`pdb.xml` 里的列不要用触发器、Generated Column 改值：对象里看不到改后的值，之后按旧值算出来的修改会盖掉它；Generated Column 直接插不进去。只写别的表（审计）的触发器没有问题。
- 身份表只在事务内有效；跨事务/跨请求不共享。

这条保证替代了早期的"同一行两个对象就 panic"守卫：现在不是报错，而是把第二次扫描出来的对象解析成第一次的记录。

### 2.3 落库时机在事务提交前，不在 `SetXxx` 时

`SetXxx` / `Delete()` 只改内存；真正的 UPDATE / DELETE 由 `Procedure` 在业务回调返回后统一 flush。`Insert` / `InsertAll` 例外：要拿回自增主键，当场执行。所以：

- 一次事务里所有修改合并成一个 `pgx.Batch` 发出，一次往返；任何一条失败（包括 UPDATE / DELETE 没命中任何行，`dbpool.ErrRowNotFound`）→ 整体回滚。
- 事务中途查库看到的是**库里的值**。框架不去兼容"改了再查"，而是把会读错的写法封死（见 2.7）：
  - 改了某些列、还没落库，再按这些列做条件查同一张表 → panic（`dbctx.CheckPredicate`）。SELECT 按库里的旧值过滤，会多行或漏行。改别的列不受影响；按主键查走身份表，也不受影响。
  - 同一事务里删了再插同一个唯一键 → INSERT 先于 DELETE 到达数据库，撞唯一索引，整个事务回滚。这是约定：要"重置"一行就改它的列，不要删了重建。
  - 业务手写的 SQL 同样只看到库里的值；手写 SQL 要读本事务改过的数据时，把它放到修改之前。
  - 本事务删了某张表的行、还没落库，再带 LIMIT 查这张表 → panic（`dbctx.CheckNoPendingDelete`）。查询会滤掉已删除的行，SQL 截出来的 n 行里有它们时就返回不到 n 行，而库里其实还有，调用方会以为没有下一页。不带 LIMIT 的查询照常，滤掉就是对的。

### 2.4 错误在回调里靠 panic 传播，在事务边界变成返回值

业务回调里不需要逐个检查 SQL 错误：生成代码的查询和 `Insert` 遇到 pgx 错误（连接断开、超时、约束冲突……）时，以内部的 abort panic 结束当前的 `Procedure` / `Query`。`QueryOne` 查不到返回 nil（`ErrNoRows` 不算错误，SQL 日志里也记 INFO）。

事务边界按 panic 的来源分两类处理（和 goxdb 的 `abort` 相同）：

- **SQL 错误变成返回值**：`Procedure` 回滚（恢复内存、回滚 SQLTx、执行 AfterRollback）后把错误返回给调用方；`Query` 同样返回它。错误写明是哪条语句（`pdbgen: SELECT ... FROM "user_red_envelope" WHERE "id" = $1: ...`），原错误可以用 `errors.Is` / `errors.As` 取出：唯一键冲突是 SQLSTATE 23505 的 `*pgconn.PgError`，预算到期是 `ErrTimeout`（同时是 `context.DeadlineExceeded`），调用方取消是 `context.Canceled`。所以调用方能按错误分类处理（"名字已被占用"、"服务器忙"、客户端已断开），不用 `recover`。
- **其他 panic 回滚后原样重抛**：业务自己的 panic，以及误用（脱离事务的实体、事务外调用、改了条件列再查，见 2.7）。要接住它就包住整个 `Procedure` / `WithTx` 调用。

**回调里不要 `recover`**：它会连框架的 abort 一起吞掉。SQL 出错之后事务已经作废，COMMIT 会变成回滚；`ErrRowChanged` 也会回滚（2.2）；但误用的 panic 被吞掉之后事务照常提交，只是那一处修改没有生效。

`fn` 里调用 `runtime.Goexit`（测试里的 `t.Fatal` / `t.FailNow` 就是它）同样回滚，AfterRollback 照常执行。

业务自己用 `dbctx.SQLTxFromCtx(ctx, ptable.DBName)` 执行的 SQL 照常返回 error，由业务决定怎么处理。

### 2.5 查询按 ctx 取连接

| 在哪里调 | 用哪条连接 | 参与身份表解析 | 返回的实体 |
|---|---|---|---|
| `GetByXxx` / `ListByXxx` / `GetAll`，在事务里 | 事务 | 是 | 可以改 |
| 同上，在 `dbpool.Query` 里 | 连接池 | 否 | 只读（脱离事务） |
| `Insert`、手写的写操作 | 只能在事务里（否则 panic） | 事务 | — |
| `dbpool.Query` 本身 | 不能在事务里（是则报错） | 连接池 | — |

查询方法只有一个版本，连接由 `dbctx.ReaderFromCtx` 按 ctx 取：事务里用本事务，读得到本事务还没提交的修改；不会在事务里从池里另取一条连接读到旧值。两边都不在时 panic。

### 2.6 失败时恢复内存对象

- 对象第一次登记进事务时（查询返回前，或 `Insert` 发 SQL 前），事务调用 `SnapshotState()` 保存整条快照——生成的实体只有值字段，快照就是一次结构体拷贝。再次查到、换成新值时（2.2），快照也换成新值。
- 业务返回错误、panic、flush 失败，或者 COMMIT 确定没有提交（第 3 节）时，`Procedure` 先恢复所有快照，再回滚 SQLTx，最后执行 AfterRollback 钩子。`Insert` 过的对象恢复成插入前的样子（主键 0、未加载），可以在新事务里重新插入。
- COMMIT 的结果不确定时，**不回滚内存对象**，也不执行提交/回滚钩子；调用方应丢弃这批对象。

### 2.7 约定即约束

框架不为不支持的写法做兼容，而是让它们当场失败：

| 写法 | 结果 |
|---|---|
| 事务里再开事务（`Procedure` / `WithTx` 嵌套） | 返回 `ErrNestedTransaction`，内层不执行 |
| 改事务外查出来的实体，或者改已经结束的事务里的实体 | `SetXxx` / `Delete` panic：实体已脱离事务，改了也不会落库 |
| 按值拷贝实体（`e := *ptable.XxxTable.GetById(ctx, id)`、按值内嵌、`&ptable.Xxx{}`），再改或删除这个副本 | `SetXxx` / `Delete` panic：事务只认原来的指针，改副本不会落库。只读副本没问题；分区表的实体不检查 |
| 改标记了删除的实体 | `SetXxx` panic：改了也不会落库 |
| 拿已经结束的事务的 ctx 查询、插入、注册钩子（漏到 goroutine 里，或者钩子里用了外层的 ctx） | panic |
| 几个 goroutine 同时用一个事务或它的实体 | 框架不检查，`go test -race` 能报 |
| 改了查询条件列之后再按这些列查同一张表 | panic（见 2.3） |
| 改过的行再次查到时库里的值变了 | 返回 `ErrRowChanged`，回滚（见 2.2） |
| 库里有主键是 0 的行 | 查到、插入得到它时返回 `dbctx.ErrZeroID`，回滚（见 2.2） |
| 删了某张表的行、还没落库，再带 LIMIT 查这张表（Select 链的 `Limit` / `First`） | panic（见 2.3） |
| Select 链的 `Where<列>` / `And<列>` 用了 `>`、`>=`、`<`、`<=` 以外的运算符（包括 `=`），`Where` 和 `And` 在同一边，`Limit` 的 n 不大于 0 | panic；链的其余写错（列不在索引里、少了 `OrderBy`、`Limit` 后接 `First` 等）编译不过 |
| 改声明了 `lock` 的表的行，却没有持有保护这一行的锁 | `SetXxx` / `Delete` panic（见 2.8） |
| 普通表没写 `lock` | genbean 报错（见 2.8） |
| 改分区表（4.1）里插入过的、查出来的行 | `SetXxx` panic：只追加 |
| 查分区表却没给分区列的范围 | 编译不过（4.1） |
| 查分区表时分区列的范围写反，或者值不是 unix 秒（毫秒、ticks、`math.MaxInt64`） | panic（4.1） |
| 事务外调用 `Insert` / `dbctx.AfterCommit` / `dbctx.AfterRollback` | panic |
| 既不在事务里也不在 `dbpool.Query` 里调用 `GetByXxx` / `ListByXxx` / `GetAll` | panic |
| 事务里调用 `dbpool.Query` | 返回 `ErrInTransaction` |
| `Insert` / `InsertAll` 一个已经插入过、查出来的、按值拷贝的对象；`InsertAll` 里有 nil、同一个对象列了两次 | panic，一行都不插 |
| 事务结束后再用 `dbctx.SQLTxFromCtx` 的结果 | panic |
| 删了再插同一个唯一键 | 数据库报唯一约束冲突，事务回滚，返回 23505 |
| 没有 `Open` / `Init`（或者已经 `Close`）就开事务、查询 | 返回 `ErrNotOpen` |
| 已经打开时再 `Open` / `Init` | 返回 `ErrAlreadyOpen` |
| `pdb.xml` 里不认识的元素和属性、写不对的值 | `LoadSchema` 报错（见第 4 节） |

实体脱离事务的时机：事务外查询返回时；事务结束时（提交、回滚、提交结果不确定），事务里登记过的已加载实体全部脱离。新对象（`NewXxx()` 创建、还没插入或插入被回滚）不受影响。

生成器同样只接受框架支持的 schema（见第 4 节）。

有意不做的：

- **savepoint / 部分回滚**：只有事务级回滚，要能单独失败的部分放到另一个 `Procedure` 里。内存快照也得跟着分层，目前没有业务需要。
- **自动重试**：见 3.1。
- **一个事务持有多把锁**：见 2.8。
- **给 bigint 咨询锁分命名空间**：bigint 形式的 key 约定只给 uid 用，别的业务锁用 `AdvisoryLock2(ns, id)`，两种 key 互不重叠。

### 2.8 行由哪把锁保护：`lock` 列

玩家数据靠 uid 咨询锁串行（第 3 节）：同一个玩家的请求一个接一个执行，UPDATE 写绝对值（`SET total = 4`）才是安全的。前提是**改哪个玩家的行，就持有哪个玩家的锁**。这条以前只是约定：持有 A 的锁去改 B 的行，或者 GM 工具用 `WithTx` 忘了加锁，和 B 自己的请求并发时两个事务都提交成功，后提交的 UPDATE 覆盖先提交的，静默丢掉一次修改（审查时用探针在本地 PG 上复现过）。

在表上写 `lock`，把它变成约束：

```xml
<table name="user_mail" bean="Mail" lock="uid">
```

- `lock` 是 bean 里的一个 int64 变量（可以是主键：user 表的 `id` 就是 uid）。每一行由 key 等于这一列的值的 bigint 咨询锁保护。
- 事务登记从库里查出来的行（任何查询：`GetById`、索引查询、列表、`GetAll`）时，如果没有持有这把锁（`ProcedureOptions.Lock` 是 `AdvisoryLock(key)` / `TryAdvisoryLock(key)`，key 等于这一行的值），这一行在本事务里只读：读照常，`SetXxx` / `Delete`（包括 `DeleteById`）当场 panic，写明这一行由哪把锁保护。和 detached 一样在写的那一行失败，单线程的测试就能抓到，不用等真的并发撞上。
- 本事务 `Insert` 的行可以改：新建的行没有别的写者。给别的玩家发邮件这类插入不需要对方的锁。
- 双 int32 的锁（`AdvisoryLock2`）和不加锁的事务不保护任何声明了 `lock` 的行。
- 判断用的是这一行从库里读出来时 lock 列的值。改 lock 列本身（把这一行转给另一个玩家）只要持有原来那个玩家的锁。
- 普通表必须写明 `lock`，漏写时 genbean 报错：玩家的表忘了写不会有别的提示，并发时才静默丢更新。全服数据、配置这类不归某个玩家的表写 `lock="none"`，框架不检查，同一行会不会被并发修改由业务自己保证。分区表只追加，不能写 `lock`。genddl 不看 `lock`，所以 `-base` 可以用没写的旧 `pdb.xml`。
- 一个事务只处理一个玩家、只持有一把锁，不提供同时持有多把锁的写法：要改另一个玩家的数据，就给那个玩家开一个持有他的锁的 Procedure，或者改成插入。
- 开销：登记每一行时一次类型断言和一次比较；setter 多读一个布尔字段。
- 生成的实体实现 `dbctx.Owned`（`LockKey` / `MarkForeign`），生成代码里有 `var _ dbctx.Owned = (*X)(nil)`：这是个可选接口，签名一旦对不上检查就会悄悄失效，所以要在编译期断言。

和 goxdb 的对应：goxdb 访问记录时自动加记录锁，改到的记录一定被本事务锁着；改不归任何活跃事务的 bean 时 panic `ErrNotOwned`。pdbgen 的锁是请求开头显式拿的咨询锁，框架不知道请求会访问哪些行，所以改成"登记时核对、改的时候 panic"。

### 2.9 实体的状态

生成的实体没有状态字段，状态由 `loaded` / `dirty` / `deleted` / `foreign` / `detached` 组合出来：

| 状态 | 怎么进来 | `SetXxx` | `Delete` | `Insert` | 提交前 flush |
|---|---|---|---|---|---|
| 新建 | `NewXxx()` | 可以 | 什么都不做 | 可以 | 不发 SQL：忘了 `Insert` 就不落库，没有提示 |
| 干净 | 事务里查出来；`Insert` 之后 | 可以，值变了进"已改" | 可以 | panic | 不发 SQL |
| 已改 | `SetXxx` 改了值 | 可以 | 可以，不再发 UPDATE | panic | UPDATE 改过的列 |
| 待删除 | `Delete()` / `DeleteById` | panic | 什么都不做 | panic | DELETE |
| 别人的行 | 事务里查出来，但没持有它的锁（2.8） | panic | panic | panic | 不发 SQL |
| 脱离事务 | `dbpool.Query` 里查出来；事务结束 | panic | panic | panic | — |

事务结束时怎么变：

| 事务结果 | 查出来的对象 | 本事务 `Insert` 的对象 |
|---|---|---|
| 提交成功 | 保留改后的值，脱离事务；删除的仍然是已删除 | 保留主键和值，脱离事务 |
| 回滚 | 恢复成最后一次从库里读到的值，脱离事务；删除标记取消 | 恢复成插入前的样子，变回"新建"，可以在新事务里再 `Insert` |
| 结果不确定 | 停在改后的值，脱离事务。库里不一定是这个值，丢掉重新查 | 同左，不能再 `Insert`：可能已经插进去了 |

- 脱离事务是终点：没有"重新加入事务"，要改就在新事务里重新查。
- 没 `Insert` 过的新对象不归任何事务管，事务结束对它没有影响。
- 分区表（4.1）只有两种状态：新建，和插入过 / 查出来的（只读）；回滚同上。

## 3. 事务、锁与超时

包级函数用的是默认句柄：`dbpool.Open(ctx, Config)` 打开，`dbpool.Init(ctx, schema)` 是用 `pdb.xml` 根元素上的参数打开（`Open(ctx, SchemaConfig(schema))`），`dbpool.Close()` 关掉。同一时刻只有一个默认句柄，再 `Open` 返回 `ErrAlreadyOpen`；没打开时 `Procedure` / `Query` 返回 `ErrNotOpen`。`Close` 之后可以再 `Open`。

- **再连别的库**：`dbpool.New(ctx, Config) (*DB, error)` 开一个句柄，`DB` 的 `Procedure` / `WithTx` / `Query` / `Close` / `Stats` 和包级函数一样，各用各的连接池和参数。每个 `pdb.xml` 写一个不同的 `name`（只连一个库可以不写），`Config.Name` 取它；生成器把它生成成包里的常量 `DBName`（文件 `pdb.pdb.go`）。事务和 `Query` 放进 ctx 的连接池都记着自己是哪个库开的，`dbctx.SQLTxFromCtx(ctx, db)` / `ReaderFromCtx(ctx, db)` 按库名取，对不上直接 panic（误用，见 2.7）：否则在 A 库的事务里查 B 库的表，SQL 会发到 A 库上，到运行时才报"表不存在"，同名的表还会读写错。生成的 `GetById` 先取事务、再查缓存，同理。不同库的事务不能嵌套（`ErrNestedTransaction`），也不会一起提交。

- **时长一律是 Go 的写法**：`pdb.xml` 里的时长属性（下面这 10 个和 `<partition>` 的 `interval`）用 `time.ParseDuration` 解析：`300µs`、`200ms`、`1.5s`、`1m30s`、`1h`。必须带单位，不支持 `d`、`w`、月、年；没有单位的数字（`0` 除外）、负数、写了但是空的值、溢出都报错，不猜单位。`Config` 里拿到的就是解析出来的 `time.Duration`，不丢精度。

    | 属性 | 不写或写 `0` 时 |
    |---|---|
    | `poolMaxConnLifetime`、`poolMaxConnIdleTime`、`poolHealthCheckPeriod` | 用连接串里的参数，也没有就用 pgx 的默认值 |
    | `statementTimeout`、`idleInTransactionSessionTimeout`、`lockTimeout`、`serverTransactionTimeout` | 不下发，用库、角色的设置 |
    | `transactionTimeout` | 客户端不另外限时 |
    | `commitTimeout` | COMMIT、ROLLBACK 最多等 30s |
    | `slowSQL` | 不记慢 SQL（`showSQL` 照常） |
- **零值用默认值**：`Config`（以及 `pdb.xml`）里没写的连接池参数沿用 pgx 的默认值（连接串里的 `pool_max_conns` 等参数照常生效），只有写了的才覆盖。负数当没写；`MinConns` 大于 `MaxConns` 时 `Open` 报错。以前没写的属性被当成 0 覆盖上去：`poolHealthCheckPeriod` 没写时 pgx 的后台 goroutine 会 panic，整个进程崩掉；`poolMaxConnLifetime` 没写时连接永不过期。
- `statementTimeout` / `idleInTransactionSessionTimeout` / `lockTimeout` 拼进 BEGIN：`BEGIN ISOLATION LEVEL READ COMMITTED; SET LOCAL statement_timeout = ...; ...`。不带参数的 Exec 走简单协议，一次往返发完，所以**每个事务都有这三个超时**，加不加锁都一样，也不多花往返。拿咨询锁的语句也拼在同一条消息的最后，这三个超时对它同样生效。这三个和 `serverTransactionTimeout` 下发时换成整数毫秒，向上取整（`300µs` 是 1，`1.5ms` 是 2）：PostgreSQL 里 0 表示不限，不足 1ms 的不能变成 0。取整后超过 PostgreSQL 的上限 2147483647ms（约 24.8 天）时 `Open` 报错，写明是哪一项；别的时长没有这个上限。
- `transactionTimeout` 是客户端预算：一次 `Procedure`（BEGIN 到 COMMIT 前）或一次 `dbpool.Query` 回调的总时长上限。超过时返回 `ErrTimeout`（同时满足 `errors.Is(err, context.DeadlineExceeded)`）；调用方自己的 ctx 到期或被取消时不带 `ErrTimeout`，调用方能分清"服务端慢了"和"客户端走了"。ctx 到期时 pgx 立刻返回、关掉这条连接，并在后台另开一条连接发 CancelRequest，服务端正在跑的语句随之停下（直连实测在 0.1 秒左右）。取消请求**不保证送达**（网络断了、连不上新连接），兜底仍然靠 `statement_timeout`。
- `serverTransactionTimeout`（`Config.ServerTransactionTimeout`）是服务端的兜底：PG 17+ 的 `transaction_timeout`，和另外三个一起拼进 BEGIN。客户端预算到期后，取消请求没送到时服务端的事务可能还在跑，`statement_timeout` 管不住"每条都不慢、加起来很慢"，也管不住语句之间的空闲；有了它，服务端的事务也有总时长上限。注意：
    - 它超时是**断开整个会话**（FATAL，SQLSTATE 25P04），不是取消语句。经过 pgBouncer 时，pgBouncer 到 PG 的那条连接会被关掉，所以它只做兜底，必须**大于** `transactionTimeout`（比较原始的时长，不是取整后的毫秒；否则 `Open` 报错），让调用方先拿到 `ErrTimeout`。
    - 默认 0 不下发：PG 17 之前没有这个参数，下发了每个事务都会因为 42704 失败。
    - 在事务里 `SET LOCAL` 时，从设置的那一刻开始计时，语句之间的空闲也算（PG 18 实测）。比从 BEGIN 开始算晚的只是同一次往返里的时间。
- `dbpool.Query` 没有事务，`SET LOCAL` 管不到。预算到期时同样靠 CancelRequest 停下服务端的语句；要兜底，用角色级设置 `ALTER ROLE app SET statement_timeout = '5s'`（经过 pgBouncer 事务池也生效；放在连接参数里会被 pgBouncer 拒绝）。PG 17+ 也可以在角色上设 `transaction_timeout`，它同样管自动提交的单条语句；事务里的 `SET LOCAL` 会覆盖它。
- **不写 `transactionTimeout` 时，等池里的连接没有上限**：连接被占满时请求一直排队，直到调用方自己的 ctx 到期。线上要写。
- **预算是协作式的**：框架不会打断 `fn`。`fn` 返回后、flush 后各看一次 ctx，到期或者取消了就回滚，不发 COMMIT；`dbpool.Query` 的回调返回后同样看一次。`fn` 自己返回了错误时，返回的是它的错误。
- **COMMIT 报错时分两种**。确定没有提交，按回滚处理（恢复内存、执行 AfterRollback、返回原错误）：事务之前已经出错，COMMIT 被当成 ROLLBACK；PostgreSQL 在 COMMIT 时报 `ERROR`（延迟约束 23503 / 23505、延迟触发器、串行化失败 40001）；发 COMMIT 之前连接就已经断了，没有发出去。其余都是 `ErrCommitUnknown`，包括 `FATAL`，SQLSTATE `08007`、`40003`（这两个的意思就是"结果未知"），以及 pgBouncer 自己报的错（它不带 PostgreSQL 的 `V` 字段，说明不了事务的结果）。有没有发出去是框架发之前自己看连接的状态，不用 `pgconn.SafeToRetry`：等结果时连接断开，pgx 报的也是 `conn closed`、也说可以放心重试，这时数据库可能已经提交了（`TestCommitResponseLost`）。
- `COMMIT` 一旦发出，就不受预算和调用方取消的影响：要等到结果，避免"客户端不知道提交成功没有"导致重试重复发放。但最多等 `commitTimeout`（`Config.CommitTimeout`，默认 30s）：网络半断时 pgx 会一直等到 TCP 超时（Linux 默认十几分钟），请求和连接都挂在那里。等不到结果（超时或连接断开）返回 `ErrCommitUnknown`：可能提交了也可能没有，内存对象不回滚，两种钩子都不执行。ROLLBACK 同样最多等这么久，等不到就关掉连接，由服务端回滚。
- 咨询锁是**替代 `SELECT ... FOR UPDATE` 的行级串行手段**，在事务开头获取（见 3.1）。玩家请求用 try 版，GM/RPC 写请求用阻塞版（README）。单 bigint 和双 int32 是两个互不重叠的 key 空间。

- **事务固定是 READ COMMITTED**，写在 BEGIN 里，不用库、角色的默认值，也没有配置项。咨询锁靠它才有意义：READ COMMITTED 每条语句重新取快照，等到锁之后的查询能看到前一个持有者提交的数据。REPEATABLE READ 和 SERIALIZABLE 的快照在事务的第一条查询就定了，也就是拿锁那条，那时前一个持有者还没提交：等到了锁读到的仍是旧值，"没有才插"会插两次，而且两个事务都提交成功（`TestLockWaitReadsCommitted`）。
- **拿锁和 BEGIN 是一次往返**（`DB.begin`）：try 锁写成 `SELECT 1 WHERE pg_try_advisory_xact_lock(...)`，拿到了是一行、没拿到是零行，从语句的结果就能知道，不用再问一次；没有确认拿到锁一定不进回调。没拿到、等超时时先 ROLLBACK，连接留在池里。业务的查询不能也拼进来：和拿锁写在同一条语句（CTE）里时，快照在等锁之前就定了，读到的是前一个持有者提交之前的旧值，写回去就丢更新。
- 事务由框架自己的 `sqlTx` 管，不用 `pgx.Tx`（它的 `BeginTx` 不返回语句的结果）。事务结束时没能正常 COMMIT / ROLLBACK 的连接（断了、还有没读完的结果）当场断开，不还给池。`dbctx.SQLTxFromCtx` 的结果留到事务结束后再用会 panic。

**已知限制**：框架一次只挂一把锁，多把锁的获取顺序由业务自己保证；行的 UPDATE 顺序 = 对象注册顺序（首次查询顺序），一次事务锁多把锁时这个顺序会参与死锁判定。当前"一次事务一个 uid 一把锁"的模型下不存在这个问题。

### 3.1 Procedure 入口

`dbpool.Procedure(ctx, opts, fn)` 是事务的唯一入口，`WithTx(ctx, fn)` 是不加锁的简写：

```go
type ProcedureOptions struct {
    Lock    LockSpec      // 零值 = 不加锁
    Timeout time.Duration // <=0 表示只用 pdb.xml 的 transactionTimeout
}

func Procedure(ctx context.Context, opts ProcedureOptions, fn func(context.Context) error) error
```

锁用构造器生成：

```go
Procedure(ctx, ProcedureOptions{Lock: TryAdvisoryLock(uid)}, fn)       // 单 key，try
Procedure(ctx, ProcedureOptions{Lock: AdvisoryLock(uid)}, fn)          // 单 key，阻塞
Procedure(ctx, ProcedureOptions{Lock: TryAdvisoryLock2(ns, id)}, fn)   // 双 int32，try
Procedure(ctx, ProcedureOptions{Lock: AdvisoryLock2(ns, id)}, fn)      // 双 int32，阻塞
```

返回值：`nil` 表示提交成功；`fn` 的错误、SQL 错误（2.4）、flush 失败、COMMIT 确定没有提交的错误原样返回；`ErrAdvisoryLockNotAcquired`（锁拿不到）、`ErrTimeout`（超过预算）、`ErrCommitUnknown`（提交结果不确定）、`ErrNestedTransaction`、`ErrNotOpen`。`fn` 的 panic 回滚后原样重抛。

- `Timeout` 与 `transactionTimeout` 同时生效时取更早到期的那个；COMMIT 不受这个预算影响，只受 `commitTimeout` 限制。
- **不自动重试**：try 锁拿不到返回 `ErrAdvisoryLockNotAcquired`，由业务返回"稍后再试"或在上层重试；框架不在请求里空转。blocking 锁由 `lock_timeout` 限制等待，等超时同样返回 `ErrAdvisoryLockNotAcquired`——调用方只需要认这一个"忙"信号。`fn` 只执行一次。
- **不能嵌套**：ctx 里已经有事务时返回 `ErrNestedTransaction`。嵌套事务会从池里另拿一条连接：同一把锁自己等自己，同一行在两个事务里各有一个对象互相覆盖，并发高时连接池互等。

### 3.2 提交后 / 回滚后任务

`dbctx.AfterCommit(ctx, fn)` / `dbctx.AfterRollback(ctx, fn)` 把任务挂到当前事务：

- **AfterCommit** 只在 COMMIT 明确成功后执行。
- **AfterRollback** 在事务回滚后执行：业务返回错误、SQL 出错、panic、`runtime.Goexit`、flush 失败、发 COMMIT 之前到期或取消，以及 COMMIT 报错但确定没有提交；执行时内存对象已经恢复。BEGIN 或拿锁就失败时没有进回调，也就没有注册过钩子。
- **COMMIT 之后走哪条路**，报错时怎么区分后两种见第 3 节：

    | COMMIT 的结果 | `Procedure` 返回 | 内存对象 | 执行的钩子 |
    |---|---|---|---|
    | 成功 | `nil` | 保留改后的值 | AfterCommit |
    | 确定没有提交 | 原来的错误 | 恢复 | AfterRollback |
    | 不确定 | `ErrCommitUnknown` | 不恢复，调用方丢弃 | 都不执行：可能已经提交，不能发失败通知；也可能没有提交，不能发成功通知。由业务按请求 ID 核对或者重试 |
- **顺序**：都按注册顺序执行；同步执行在调用方 goroutine 上，慢钩子会拖慢请求。
- **只能在事务里注册**：没有事务时 panic——在没有提交点的地方注册"提交后"任务，一般是 ctx 传错了。
- **上下文**：钩子拿到的是调用方 ctx 去掉取消/超时、且不带事务的副本；保留请求 ID 等值。钩子里可以开新事务（`Procedure`），查库用 `dbpool.Query`。
- **panic**：单个钩子 panic 只记日志（slog），后续钩子继续执行；已经提交的数据不受影响。
- **耗时**：框架不给钩子设超时，会访问外部服务的钩子自己设。钩子的耗时不算在 `ProcedureTime` 里，看 `HookTime`（3.3）。
- **不同事务的钩子之间没有顺序**：钩子执行时锁已经随 COMMIT 放掉，同一个玩家的下一个请求可能先发出它的包。要保证顺序，包里带业务的版本号。
- **不保证送达**：提交之后、钩子跑完之前进程退出，钩子就丢了；结果不确定时也不执行。必须送达的（发奖、扣费通知），在同一个事务里插一行待发送记录，由另外的任务发送、按业务 id 去重，框架不提供。
- **用途**：发包、RPC、事件等外部副作用放 AfterCommit；失败通知放 AfterRollback。不要在钩子里做能失败并需要回滚的业务。

### 3.3 统计

`dbpool.ReadStats()` 返回 Open 以来的计数快照，由使用方导出到自己的监控（比如用 `expvar.Func` 包一层）；框架不依赖任何监控库，也不注册 expvar。

- `Procedures`：每次 Procedure 按结果记一项：`Committed`、`Busy`（锁没拿到）、`TimedOut`（超过预算）、`Failed`（其他原因没有提交，包括 BEGIN 失败和 `runtime.Goexit`）、`Panicked`、`Unknown`（提交结果不确定）。被拒绝的调用（嵌套、没有打开）不计。
- `ProcedureTime`：每次 Procedure 的耗时分布，从等池里的连接开始，到 COMMIT / ROLLBACK 有了结果，不含钩子。不管什么结果都记一次，`Count` 等于 `Procedures` 各项之和。
- `LockTime`：加锁的 Procedure 发出 BEGIN 和拿锁的语句、等到结果的耗时分布（一次往返加上等锁），拿到、没拿到都记；不加锁的 Procedure 不记。
- `DBCalls`：所有 Procedure 和数据库**逻辑交互**的次数，发一次、等一次结果算一次：一条语句是一次，一个 Batch 不管几条也是一次，BEGIN（带着加锁）、COMMIT、ROLLBACK 各一次。它不是网络包数，也不保证等于网络上的收发轮次；直连时两者相等（`TestRoundTrips` 用 TCP 代理数过），只有两样例外：连接空闲超过 1 秒时 pgxpool 借出前的一次 ping，大结果、大 Batch 分成的多个包。`Statements` 是其中业务的 SQL 条数，不含事务控制和加锁。
- `HookTime`：一次 Procedure 执行全部钩子的耗时分布，没注册钩子的不记；`HookPanics` 是 panic 的钩子个数，详情在日志里。
- 分布都是 `Histogram{Count, Sum, Buckets}`，形状和 Prometheus 的 histogram 一样：桶是累计的，上界固定，从 1ms 到 10s。
- `Pool`：pgxpool 的统计（连接数、借连接的次数和等待时间、等不到连接的次数等）。
- 比率自己算：锁冲突率是 `Busy` 除以 `LockTime.Count`。`Unknown` 不为 0 就应该告警，按业务核对。
- 怎么看：`ProcedureTime` 变慢时，`LockTime` 跟着变慢是在等锁，`Pool` 的等待时间变长是连接不够，都没有就是 SQL 或业务代码慢，看慢 SQL 日志（3.4）。`DBCalls` 除以 `ProcedureTime.Count` 是每次事务的平均往返，明显大于 4 就是在循环里逐条查、逐条插；是哪个请求，看 `slow procedure` 日志。
- 开销：每次 Procedure 做几次原子加法，不分配内存（`procedureCounters` 是 atomic：各个请求 goroutine 不加锁地累加）。

### 3.4 SQL 日志

两个开关，都不写时一条也不记：

| | 正常的语句 | 慢的语句 | 失败的语句 | BEGIN / COMMIT |
|---|---|---|---|---|
| `showSQL="true"` | Info | Info（同时配了 `slowSQL` 时 Warn） | Error | 失败才记 |
| `slowSQL="200ms"`（`Config.SlowSQL`） | 不记 | Warn | Error | 慢了、失败才记 |

线上建议只配 `slowSQL`。慢是指 `cost` 达到这个值，阻塞版咨询锁等锁的时间也算。

配了 `slowSQL` 时，总耗时达到它的 `Procedure` 记一条 Warn `slow procedure`，`dbpool.Query` 记 `slow query callback`，带着 `cost`、`calls`（逻辑交互次数）、`statements`（SQL 条数）。每条语句都不慢、只是次数太多的请求，语句日志里看不到，靠这一条发现；日志带着调用方的 ctx，handler 能取出是哪个请求。

**参数只在 `showSQL` 打开时写进日志**：参数里有玩家的数据（token、聊天内容）。只配 `slowSQL` 时，慢的、失败的语句记 SQL 模板，`$1` 原样保留。注意失败日志的 `err` 是 PostgreSQL 的原文，个别错误会带上出错的值（比如 `invalid input syntax for type bigint: "..."`）；`Detail` 里的键值不在其中。手写 SQL 直接拼进去的字面量也照样会记。

单条语句最多记 8 KB，一个 Batch 最多记 50 条，超出的只写长度和条数。

`showSQL="true"`（`Config.ShowSQL`）时给连接挂 pgx 的 tracer（`sqlTracer`），每条语句记一条 `sql` 日志，一个 Batch 合并成一条 `sql batch`，参数换成字面量，可以直接粘去 psql 跑。落点用 `dbpool.SetLogger` 换，任何时候都可以调用（`sqlLog` 是 atomic：随时可能被写，每条日志都不加锁地读）；不设就用调用时的 `slog.Default()`。

- 结果读完、`Rows` 关闭时才记：执行中的错误（`statement_timeout`、除零……）要读行时才出现，`Query` 返回时还看不到。所以 `cost` 包含调用方逐行 `Scan` 的时间，不包含等池里连接的时间。
- BEGIN、COMMIT 慢了或失败才记（每个事务都有，正常的不记）；带着加锁的 BEGIN 照常记，看得到拿的是哪把锁；ROLLBACK 不记，它只在连接已经断了时失败。
- 手写 SQL 自己发的 Batch 也记。flush 的 UPDATE 没命中行（`ErrRowNotFound`）对 pgx 来说是成功的，日志里是 INFO，错误由 `Procedure` 返回。
- 日志是在 tracer 里记的：按调用栈找业务代码位置的 handler，除了 pdbgen 还要跳过 `github.com/jackc/pgx` 的帧。
- 先看这个级别会不会输出，不会就不格式化：格式化一条语句约 750ns、6 次分配。以前 showSQL 打开、handler 只收 Error 时，一次最小的 Procedure 从 61 次分配变成 82 次。
- 日志带着调用方的 ctx（`LogAttrs(ctx, ...)`），handler 可以从 ctx 里取请求 ID 之类的属性。
- 钩子 panic 的日志也走这个落点。

## 4. 生成代码的形状

| 生成物 | 说明 |
|---|---|
| `NewXxx()` | 新对象，还没有身份；`SetXxx` 之后 `Insert` |
| `GetById` | 主键查询；在事务里先查身份表，命中不发 SQL |
| `ListByIds(ctx, ids)` | 按一组主键查，一次往返，按主键从小到大返回；重复的只算一个，没有的、本事务里删除了的不在结果里。和 `GetById` 一样先查身份表，只查本事务还没读过的 |
| `DeleteById` | 先 `GetById`（缓存优先），找不到返回 false；找到后标记删除 |
| `GetByYyy` | **unique 索引**查询（`index unique="true"`） |
| `ListByYyy` | **非 unique 索引**查询，返回 `[]*Xxx`。查询的参数名就是列名，和函数体里用的名字（如 `scanMail`、`len`）重名时加 `s` |
| `ListByYyys(ctx, …, 一组值)` | 索引写了 `batch="true"` 时另外生成，最后一列给一组值（`= ANY`），一次往返：`uid,confId` 是 `ListByUidConfIds(ctx, uid, confIds)`。空切片不访问数据库；顺序不定；其他规则和 `ListByYyy` 相同（每次都查库，2.2、2.3 的检查照做）。参数名是最后一列加 `s`：`tags,tag` 是 `ListByTagsTags(ctx, tags, tagss)`，因为 `tags` 已经有了 |
| `List<Method>`，unique 时 `Get<Method>` | **部分索引**查询（`index where="..." method="..."`），参数是 `variable` 里的列，条件常量写死在 SQL 里 |
| `Select` / `SelectBy<等值列>` | 范围、排序、LIMIT 查询的入口（Select 链），按主键和普通索引的前缀生成，见下文 |
| `GetAll` | 全表，返回 `[]*Xxx`。不分页：事务里的 `GetAll` 会把每一行都登记进身份表、拍一份快照，只用在小表上（配置、全服邮件），大表用索引查询 |
| `SetXxx` / `Xxx()` | 写入（值没变不置脏位；实体脱离事务时 panic）/ 读取 |
| `Delete()` / `IsDeleted()` | 标记删除 / 查询删除状态 |
| `Insert()` | `INSERT ... RETURNING <pk>`（经 `dbctx.InsertReturning`，出错时见 2.4），只接受还没插入过的新对象 |
| `InsertAll(ctx, objs)` | 和按顺序逐个 `Insert` 一样，主键都回填、之后能改能删，但所有行合成一个 Batch，只花一次往返。先检查完全部对象再发 SQL；有一行失败整个事务回滚，错误里写着是第几行（`row 3 of 4`），所有对象恢复成插入前的样子。空切片不访问数据库 |
| `TableName()` / `Identity()` / `FlushStmt()` / `FlushDone()` / `DirtyColumns()` / `SnapshotState()` / `RestoreState()` / `Detach()` | 实现 `dbctx.Flusher`，供运行时使用 |
| `LockKey()` / `MarkForeign()` | 只有写了 `lock` 的表才有，实现 `dbctx.Owned`（2.8）；`SetXxx` / `Delete` 先检查 `foreign` |

**循环里不要逐个查、逐条插**：每一次都是一次往返，50 次就是 50 次网络延迟。先收集好要查的值，一次查出来放进 map；先建好全部对象，一次 `InsertAll`：

```go
mails := ptable.UserMailTable.ListByUidConfIds(ctx, uid, confIDs) // 不要 for _, id := range confIDs { ListByUidConfId(ctx, uid, id) }
```

只在一个模块自己的循环里这样改。不同模块照旧各查各的：按主键重复查同一行不发 SQL，框架不提供跨模块的批量查询或预加载。

`batch` 只在确实有这种循环的索引上写，不默认给每个索引生成；部分索引和分区表不支持。切片没有长度上限，它是一个数组参数。`InsertAll` 也不分批：1000 行一个 Batch 约 18ms，再多就由业务自己分成几个事务，不然锁和连接占得太久。

Select 链：索引前面几列等值，下一列加范围条件、排序、LIMIT。用词照 SQL，写错的链编译不过：

```go
ptable.ScheduleTable.SelectByUid(ctx, uid).WhereSyncSeq(">", since).OrderBySyncSeq().Limit(n).List() // WHERE uid = $1 AND sync_seq > $2 ORDER BY sync_seq, id LIMIT $3
ptable.SummaryTable.SelectByUid(ctx, uid).WhereTime(">", start).AndTime("<=", end).OrderByTime().List()
ptable.ScheduleTable.SelectByUid(ctx, uid).OrderByStart().List()                // 不加条件，只排序
ptable.EventTable.SelectByPlayerId(ctx, pid).OrderBySeq().Desc().Limit(n).List() // 最新的 n 条
ptable.EventTable.SelectByPlayerId(ctx, pid).OrderBySeq().Desc().First()         // 最新的一条，查不到 nil
ptable.UserTable.Select(ctx).WhereId(">", lastID).OrderById().Limit(1000).List() // 按主键分批扫全表
```

- pdb.xml 不用写任何东西：pdb.xml 只描述表，查询的条件在调用处给。更复杂的查询照旧手写 SQL（`ext_*.go`）。
- 入口：主键 (id) 和每个普通索引 (c0, …, cn-1) 的每个前缀 c0…ck-1（k < n）一个入口，`k = 0` 是 `Select(ctx)`，否则 `SelectBy<c0…ck-1>(ctx, …)`，参数是这几列的等值；入口的下一列是 ck，几个索引前缀相同时一个入口有几个下一列。整个索引都等值的不生成（唯一索引用 `GetByXxx`，非唯一用 `ListByXxx`）；部分索引不生成。列的类型不限。
- 每一步是生成的一个类型，只带合法的下一步：入口上是下一列的 `Where<列>(op, v)` 和 `OrderBy<列>()`；`Where<列>` 之后只有同一列的 `And<列>(op, v)` 和 `OrderBy<列>()`；`And<列>` 之后只有 `OrderBy<列>()`。`OrderBy<列>` 返回 `dbctx.Ordered[*Xxx]`：`Desc()`、`Limit(n)`、`List()`、`First()`；`Limit` 之后只有 `List`（`First` 自己就是 `LIMIT 1`）。`v` 的类型是列的类型，字面量直接写。所以列不在索引里、范围加在等值列上、按别的列排、少了 `OrderBy`、`Limit` 后接 `First` 这些都编译不过（`internal/example/ptable/select_misuse_test.go` 守着）。中间类型导出（`MailSelectByUid` 这样），调用方能写返回半条链的函数。
- 编译期查不出来、运行时 panic 的只有：运算符不是 `>`、`>=`、`<`、`<=`（等值写在 `SelectBy…` 的参数里），`Where` 和 `And` 在同一边，`Limit(n ≤ 0)`。SQL 的等值部分是生成的常量，范围、`DESC`、`LIMIT` 由 `dbctx.Select` 拼，列名都来自生成器，运算符只有这四个，没有调用方传进来的文字。
- 补主键当第二排序列，排序列有相同值时顺序也确定；`Desc` 两列一起倒序。排序列就是主键时只排一列。PostgreSQL 在 (uid, col) 索引上走 Index Scan 加 Incremental Sort（只在相同值之间排），带 LIMIT 时读的行数和 LIMIT 相当；行数少、没有 LIMIT 时规划器也可能选 Bitmap Scan 再排序，排的只是查出来的这些行。
- 等值列和排序列（不含主键）进 `CheckPredicate`；带 `Limit` / `First` 时还要过 `CheckNoPendingDelete`（2.3）。
- 每个索引前缀都生成，有的用不上（比如按状态值排序）。没用上的只是多几行生成代码。入口方法名重复时（索引 (uid, x, y) 的 `SelectByUidX` 和列 `uidX` 上的索引）生成时报错。

改 `unique` 会改变生成的 API 形态（单行 ↔ 列表）。列表查询返回的元素在事务内都会登记进身份表；再对同一行单独 `GetById` 会返回列表里的同一个指针，不会产生第二个对象。

删除是延迟的：`Delete()` / `DeleteById` 只标记，提交前由 flush 统一发 `DELETE`；同一个事务内 `GetById` / 唯一索引 / 列表查询都会过滤掉已删除的记录；事务回滚时对象恢复成未删除状态。

genbeans 给每张表生成 `<genOutput>/<表名>.pdb.go`。`genOutput` 相对 pdb.xml 所在的目录（默认 `./ptable`），在哪个目录下运行生成器都一样。内容没变的文件不重写；要写的文件名被手写文件（第一行不是生成标记）占着时报错，一个文件都不写；输出目录里不再需要的生成文件（第一行是生成标记的 `.go` 文件）会被删掉，手写的文件不碰——所以从 pdb.xml 里删掉一张表，重新生成一次就干净了。生成的 SQL 里表名带 schema（`"public"."user_mail"`），和 genddl 建表的位置一致，不依赖连接的 search_path；`schema` 属性默认 `public`。

`pdb.xml` 由 `readxml.LoadSchema` 读，生成器和 `dbpool.Init` 用的是同一份结果。不认识的元素和属性、写不对的值（整数、布尔值、时长）、缺少的必填属性、重复的 `<primaryKey>` 都报错，带 `文件:行号`，一次全部报出来。以前这些都被 `encoding/xml` 悄悄忽略：`uniqe="true"` 会生成非唯一的 `ListByXxx`、DDL 建成普通索引，唯一约束就这么没了。元素后面的文字（`<variable .../> 自增`）是注释，不检查。

生成器只接受框架支持的 schema，其余直接报错。两个生成器共用的规则在 `readxml.Check` 里（表名、列名、类型、主键、索引、分区、名字长度和重名），genbean 和 genddl 拦下的一样；只和 Go 代码有关的（关键字、64 列、`lock`、方法名重复）只有 genbean 查：

- 主键必须是 `int64` 且 `autoIncrement="true"`（身份表、`Insert` 回填、`GetById` 缓存都按它实现）；分区的只追加表例外，见 4.1；
- 除主键外至少一列，最多 64 列（`dirty` 是 `uint64` 位掩码）；
- 列名是小写字母开头的 Go 标识符，不能是 Go 关键字（`type` 换成 `typ` / `kind`），不能和生成代码的内部名字冲突（`self`、`loaded`、`deleted`、`detached`、`dirty`、`t`、`o`、`q`、`ctx`、`query`、`dbctx`，以及 `tableName`、`delete` 这类和实体方法同名的列）；
- 类型只能是 `int64` / `int32` / `int16` / `int8` / `string` / `bool` / `float32` / `float64`；
- bean 名首字母小写之后不能是 Go 关键字、内置名字、`init` 或者生成代码导入的包（`Type`、`String`、`Error`、`Init`、`Context`），转换后也不能是 `DBName`（`pdb.pdb.go` 里的常量）；
- `package` 是能被别的包导入的 Go 包名，不能是 `_`、`init`、`main`；
- `lock` 必须是 bean 里的 int64 变量（2.8）；列名也不能是 `foreign`、`lockKey`、`markForeign`（和归属检查的字段、方法冲突）；
- 同一组列只能有一个索引，也不能和主键相同；一个 bean 只能映射一张表。
- 表名只能是小写字母开头的 snake_case（它同时是 SQL 表名、文件名和 Go 名字的一部分）。生成的文件叫 `<表名>.pdb.go`，所以表名以 `_test` 结尾没有问题，不会被当成测试文件。以 `_linux`、`_amd64` 这类平台名结尾的，Go 只在那个平台上编译，生成器不检查，不要这样起名。
- 生成的代码里不能有重复声明：同一个实体的方法（列 `state` 的 `SetState` 和列 `setState` 的 getter），查询方法（部分索引 `method="All"` 和 `GetAll`），不同表的包级名字（`user_mail` 和 `user__mail` 都生成 `UserMailTable`；bean `Mail` 的 `boxIdx` 和 bean `MailBox` 的 `idx` 都生成 `dirtyMailBoxIdx`）。全部表生成完、写文件之前检查，报出表、列或索引、行号和重复的名字，一个文件都不写。只看生成的代码，和手写的 `ext_*.go` 重名仍然由编译器报。
- 部分索引：`where` 是逗号分隔的 `变量=常量`（之间是 AND），只支持 bool 列（`true` / `false`）和整数列（按类型校验范围），不能用主键，同一列不能出现两次；必须写 `method`（大写字母开头的 Go 标识符），普通索引不能写 `method`；不写 `variable` 时索引建在主键上、查询没有参数，这时不能 unique；列加条件相同的部分索引不能重复。

genddl 的输出包在 `BEGIN; ... COMMIT;` 里（PostgreSQL 的 DDL 是事务性的），执行到一半失败不会留下半套结构。表名、列名、主键名、索引名都不能超过 63 字节：PostgreSQL 会把更长的名字截断，genddl 按全名就再也找不到它；主键名超长时每次都报名字对不上。拼出来的名字太长时用 `<index name="...">` / `<primaryKey name="...">` 起一个短的。表、主键、索引在一个 schema 里共用名字，重名也报错。

**对照已有的库时**，genddl 能自动确定的才生成，其余报错，由人处理：

- 索引要和 `CREATE INDEX` 建出来的一模一样：btree、列和顺序、唯一、条件。`hash`、`DESC`、`INCLUDE`、表达式、别的运算符类或排序规则都算对不上；`WITH (fillfactor=...)` 不管。INVALID 的索引（`CONCURRENTLY` 建到一半失败）也报错，要删掉重建。pdb.xml 里没写的索引不管。
- 要新建的表、主键、索引的名字在 schema 里已经被占用时报错，写明被什么占着：表、索引、序列、视图共用一套名字。
- 生成的 `CREATE TABLE` / `CREATE INDEX` 不带 `IF NOT EXISTS`：生成之后库又变了、名字被占了，执行时失败、整个事务回滚，不会跳过一个唯一索引还显示成功。所以同一份 DDL 只能执行一次，要重来就重新生成。
- 列的类型不符、库里可空、索引或主键的定义不同，都报错，由人改好再跑。库里多出来的列和索引不动，也不会生成 `DROP`。
- 库里有 `pdb.xml` 没有的列、又要加列时，在加列的语句前面写一段 `WARNING`：genddl 分不清改名和"删一列加一列"。是改名就换成 `RENAME COLUMN`，否则新列全是默认值，数据留在旧列里。
- 已有的主键列还不是 identity 时补上 `ADD GENERATED`，表里有行就把序列接到最大的主键后面。主键列带 `DEFAULT`（serial）、可空，或者表里根本没有主键列时报错。主键值重复要到执行时才报，整个事务回滚，数据不变。

**在线上执行**：genddl 只打印 SQL，检查过再执行。

- 用 `psql -v ON_ERROR_STOP=1 -f ddl.sql`：不加时中途出错会回滚，但 psql 的退出码仍然是 0，部署脚本会当成成功。
- 和服务的先后：加表、加列、加普通索引先执行 DDL 再更新服务（旧代码的 INSERT 不带新列，用的是默认值）；加唯一索引前先查有没有重复的行；删列先更新服务，再人工 `DROP COLUMN`。改名、改类型没有两边都能跑的中间状态，要停服，或者加新列、搬数据、再删旧列。

- 执行前先 `SET lock_timeout = '3s';`：`ALTER TABLE` 要 `ACCESS EXCLUSIVE` 锁，等锁期间会把后来的读写都堵住；等不到就失败，换个时间重来。
- 加列是常量默认值，不重写表，很快。加主键、加索引要扫全表，期间挡住写入；所有语句在一个事务里，锁拿到 COMMIT 才放。
- 大表加索引不要用输出里的那条（上面有一行注释提醒）：把它改成 `CREATE INDEX CONCURRENTLY` 单独执行（不能放在事务里），做完再跑一次 genddl 核对。它失败会留下 INVALID 的索引，genddl 会报出来。
- 空库初始化没有这些问题，整份直接执行。

部分索引的条件常量直接写进查询 SQL，不用 `$n` 参数：PostgreSQL 只在查询条件能推出索引条件时才用部分索引，参数化的 `worker_enabled = $1` 在通用计划里推不出来。bool 条件写成 `"col"` / `NOT "col"`，和库里存的形式一致。条件列和 `variable` 一样进 `CheckPredicate`。genddl 生成 `CREATE [UNIQUE] INDEX "idx_<表>_where_<method 的 snake_case>" ... WHERE ...`；已存在的索引用 `pg_get_expr(indpred)` 读出条件，和 PostgreSQL 反解这个条件的固定写法逐字比较，对不上报错，不重建。手工建的、意思一样但写法不同的条件（顺序不同、`= true`）也算对不上。

### 4.1 按时间分区的只追加表

日志、聊天记录这类只增不改、按时间清理的表，写 `<partition>`：

```xml
<table name="chat_message" bean="ChatMessage">
    <primaryKey variable="uid,npcId,seq,createdAt"/>
    <partition variable="createdAt" interval="720h"/>
</table>
```

```go
// 服务启动时和之后每天调一次，提前建好往后 90 天的分区
err := dbpool.WithTx(ctx, func(ctx context.Context) error {
    ptable.ChatMessageTable.CreatePartitions(ctx, now, now.AddDate(0, 0, 90))
    return nil
})

ptable.ChatMessageTable.Insert(ctx, m)
ptable.ChatMessageTable.InsertAll(ctx, []*ptable.ChatMessage{m1, m2}) // 几行一次往返
ptable.ChatMessageTable.SelectByUidNpcId(ctx, uid, npcId).CreatedAtBetween(from, to).WhereSeq(">", seq).OrderBySeq().List()
```

- **分区列**是 int64，约定存 **unix 秒**。存成毫秒或别的单位时，值落在所有分区之外，`Insert` 当场失败（23514），不会悄悄写错。
- **周期**：`interval` 是一个分区多长，必填，写法同第 3 节的时长。必须是 24h 的整数倍，从 `24h` 到 `87840h`（3660 天），否则两个生成器都报错，不截断：分区名只到天，间隔不是整天时可能重名。它是固定的长度：`24h`、`168h`、`720h` 是 1、7、30 天，`720h` 不是自然月。第一个分区从第一次调 `CreatePartitions` 时 `from` 那天的 UTC 零点开始，之后都接着已有的往后切。想固定分界就写 `start`：`start="2026-01-05"`（UTC 零点），或者带时区的零点 `start="2026-01-05T00:00:00+08:00"`；它只在一个分区都没有时起作用。分区名是 `<表名>_YYYYMMDD`，这一段的第一天，只给人看：起止时间从库里读，不从名字推。
- **改 `interval`**：已有的分区不动，新建的按新间隔接着切，不用搬数据。分区是提前建好的，所以要等它们用完才轮到新的。
- **主键**可以是几列（逗号分隔），不能自增；主键和唯一索引都必须包含分区列，这是 PostgreSQL 的限制（0A000）。所以数据库保证不了"不含分区列的几列唯一"，比如 (uid, npcId, seq)，要靠业务的锁。
- **只追加**：插入过的、查出来的行 `SetXxx` panic；不生成 `Delete` / `DeleteById` / `GetById` / `GetAll`，不能写 `lock`。实体没有身份（`Identity()` 恒为 0），不进身份表：同一行查两次是两个对象，因为不能改，不会互相覆盖。事务回滚时，插入过的对象照样恢复成新对象，可以改、可以重新插入。
- **`InsertAll(ctx, objs)`** 和逐个 `Insert` 一样，但所有行合成一个 Batch，只花一次往返。一行出错整个事务回滚，错误里写着是第几行（`row 2 of 3`）；有插入过的、重复的对象时 panic，一行都不插；空的什么都不做。
- **查询必须给分区列的范围**，不然 PostgreSQL 要扫每一个分区，结果是对的，只是随分区变多越来越慢。等值列里已经有分区列的不用另外给；没有的：
    - Select 链的入口后面只能接 `<分区列>Between(from, to)`，之后才是 `Where` / `OrderBy`；
    - `ListByXxx`、部分索引的 `List<Method>` 参数末尾多出 `<分区列>From, <分区列>To`。
    - 两处都是 SQL 的 `BETWEEN`，**两头都包含**：一段接一段地查时，`to` 是下一段的开始减 1，不减的话那一秒的行会算进两段。
    - 范围写反，或者值超过 9999 年的 unix 秒（传成了毫秒、ticks，拿 `math.MaxInt64` 当不限）时 panic（`dbctx.CheckPartitionRange`，等值查询也查）：数据库不会报错，只会返回空结果或者扫后面所有的分区。没有上限时传当前时间；`from` 可以是 0，但会扫前面所有的分区。
    - 带 `Limit` 时，返回不到 n 行只说明这段时间里没有更多，更早的时间可能还有。
- **建分区**：genddl 只建父表，不建分区（分区随时间变，不属于表结构）。`CreatePartitions(ctx, from, to)` 保证 [from, to] 里的每一秒都有分区：已有的不动，缺的从旁边的分区接着切，返回新建的名字；早于第一个分区的、中间的空档也会补（空档里最后一段裁短）；只能在事务里调，SQL 出错同 2.4。都有了时只有一次查询。有缺的才锁父表（`SHARE UPDATE EXCLUSIVE`）：几个实例同时建时排队，不挡这张表的读写。分区先建成普通表再 `ATTACH`，不用 `CREATE TABLE ... PARTITION OF`：后者要父表的 `ACCESS EXCLUSIVE` 锁，得等所有读写它的事务结束，期间后来的读写也被挡住。
- 不建 DEFAULT 分区：里面有某段时间的行时，那段时间的分区就挂不上去。人工挂了 DEFAULT、`MINVALUE` / `MAXVALUE` 的分区时，`CreatePartitions` 返回错误。
- **清旧数据**是人工 `DETACH` / `DROP` 整个分区，框架不做。
- genddl 核对分区方式，对不上报错：PostgreSQL 不能把已有的普通表改成分区表，要另建新表、搬数据。加列、加索引改的是父表，自动传到各个分区；给数据多的分区表加索引会挡住写入，和普通表一样要手工处理。分区名也算进 63 字节的检查。

### 4.2 向量列

```xml
<variable name="embedding" type="vector(1024)"/>
```

- 用的是 pgvector 的 `vector` 类型，1 到 16000 维。扩展由部署时用超级用户执行 `CREATE EXTENSION vector`，genddl 不管。
- **只写不读**：生成 `SetEmbedding(v []float32)`，没有 getter，`SELECT` 也不带这一列（1024 维约 4 KB）。查出来的行照样能 `SetEmbedding`，因为不知道库里原来的值，设成一样的也会发 UPDATE。
- 维数不对时 `SetEmbedding` panic；没给值就 `Insert` 时 panic：这一列是 NOT NULL，没有合理的默认值。
- 内存里存的是文本写法（`dbctx.Vector`，底层是 string），不和调用方共用切片，快照和回滚跟别的列一样。
- **最近邻查询手写**，参数用 `dbctx.NewVector(vec)`，扫描用生成的 `selectColumnsXxx` / `scanXxx`，例子见 `dbpool/testdata/vector/ptable/ext_user_memory.go`。手写的 SQL 只看得到已经落库的向量，本事务里刚 `SetEmbedding`、还没提交的看不到。
- 不能进主键和索引，分区表里不支持。不支持 HNSW / IVFFlat：带 `uid = $1` 过滤时近似索引会查不全。
- **genddl**：只能随建表一起建。给已有的表加向量列时报错，因为没有默认值，要手工加列、填好数据、设成 NOT NULL 再跑；维数和库里的不一样也报错。换 embedding 模型要重算全部向量，改维数同样手工做。
- SQL 日志（`showSQL`）里只写向量的开头和维数，这样的语句不能直接粘到 psql 里跑。

## 5. 已知缺口

1. **`dbpool.Query` 的服务端兜底要自己设**：预算到期时发的取消请求不保证送达，送不到时服务端的语句会一直跑完，要在角色上设 `statement_timeout`（第 3 节）。
2. **`lock="none"` 的表不保证发现并发修改**：两个事务改同一行时，后提交的覆盖先提交的；只有改过之后又查到这一行时才会报 `ErrRowChanged`（2.2、2.8）。
3. **分区表只有按固定天数、只追加一种**：不支持按自然月、按 uid 分区，不支持改行、删行；清旧分区要人工做（4.1）。
4. **向量只有列类型**：最近邻查询要手写，不支持向量索引（4.2）。

## 6. 设计提案

- **Procedure 与 Transaction 的职责划分与命名**：[design-procedure-transaction.md](design-procedure-transaction.md)（提案，Phase 1-5 已实施）。实施时并入本文正文，并在变更记录里留痕。

## 7. 变更记录

### 2026-12-24 pdb.xml 的时长改成 Go 的写法（不兼容）

- **改了什么**：根元素的 10 个时长属性去掉 `Ms` 后缀，值从毫秒整数改成 `time.ParseDuration` 的写法（第 3 节）；`<partition>` 的 `days` 换成 `interval`（4.1）。`readxml.Schema` 对应的字段同样改名，类型是 `time.Duration`；`Partition.Days` 换成 `Partition.Interval`。
- **为什么**：同一个数字以前是秒、后来是毫秒，看属性值认不出单位；带上单位就不会写错。
- **不兼容**：旧的 `*Ms` 属性和 `days` 报不认识的属性，不带单位的数字报 `missing unit`（包括更早的 `poolMaxConnLifetime="3600"`，那时是秒），没有兼容写法。写了但是空的时长以前当 0，现在报错；负数以前当没写，现在在 `pdb.xml` 里报错（直接写的 `dbpool.Config` 不变，负数仍当没写）。
- **新的检查**：下发给 PostgreSQL 的四个超时取整后超过 2147483647ms 时 `Open` 报错；以前要到每个事务的 BEGIN 才失败。
- **没有变的**：不写和 0 的含义、`dbpool.Config` 和 `ProcedureOptions`、分区的边界和名字、`CreatePartitions`、`dbctx.PartitionedTable.Days`。间隔换成相等的值时，生成的 Go 代码和建表 DDL 逐字节不变，不用迁移数据，已有的分区不动。
- **升级**：下面几步一次做完，旧程序读不了新的 `pdb.xml`，新程序也读不了旧的。
    1. 改所有 `pdb.xml`，包括部署时覆盖的配置、测试夹具：

        | 以前 | 现在 |
        |---|---|
        | `statementTimeoutMs="5000"`，其余 9 个 `*Ms` 同理 | `statementTimeout="5s"` |
        | 更早的 `poolMaxConnLifetime="3600"`（秒） | `poolMaxConnLifetime="1h"` |
        | `days="30"` | `interval="720h"`（天数乘 24） |
        | `slowSQLMs="0"` | `slowSQL="0"`，或者删掉 |
        | 值是空的、负数 | 删掉这个属性 |

    2. 更新 pdbgen（运行时和两个生成器一起），重新生成代码，跑自己的测试。直接用 `readxml.Schema` 字段的代码跟着改名。
    3. `gen/ddl -base old.xml` 的基准文件也用现在的写法解析：从旧版本取出来的 `pdb.xml` 先复制一份，把时长属性改好再当基准，不用改历史里的文件。


### 2026-12-23 生成器拒绝 DBName、init；资产核对不再漏判

过程和验收结论见 [tasks/2026-12-23-maintenance-readiness.md](tasks/2026-12-23-maintenance-readiness.md)。运行时没有改。

- **genbean**：重复声明的检查包括 `pdb.pdb.go`，bean 叫 `DBName` 时报错；bean 叫 `Init`、`package` 写成 `_` / `init` / `main` 时报错。以前都会生成编不过或者没法导入的代码。能用的定义生成结果不变。
- **购买示例**：道具的累计数量是负的、或者加完会溢出时返回 `ErrItemCount`，整个事务回滚。
- **测试**：核对资产时活动记录全没了的玩家以前查不出来；幂等测试逐个请求和库里的订单比；混合负载分开统计热点玩家和其他玩家；长跑中途也核对资产，只数真的发出去的终止信号。
- **文档**：3.2 以前写"COMMIT 返回错误时两个钩子都不执行"，不对：确定没有提交时执行 AfterRollback，只有结果不确定时才都不执行。验收命令都加上 `-count=1`，不用缓存的结果。

### 2026-12-23 等 COMMIT 结果时连接断开不再当成没有提交；参数名不再盖住生成代码自己的名字

过程见 [tasks/2026-12-23-maturity-assessment.md](tasks/2026-12-23-maturity-assessment.md) 和 [tasks/2026-12-23-final-fixes.md](tasks/2026-12-23-final-fixes.md)。

- **运行时**：COMMIT 发出去之后连接断开，返回 `ErrCommitUnknown`。以前网络直接断开（没有收到 PostgreSQL 的 FATAL）时当成确定没有提交：恢复内存、执行 AfterRollback，而数据库可能已经提交了，调用方照着重做就会重复发放。
- **运行时**：正在往网络上写时预算到期、调用方取消，返回的错误带上 `ErrTimeout` / `context.Canceled`。以前是一个 `i/o timeout`，认不出来，也没有计入 `TimedOut`。
- **生成代码**：查询参数和生成代码自己的名字、别的参数重名时接着加 `s`，以前生成出来编不过或者报错。能编过的生成代码不变。
- **测试**：实体生命周期的随机测试、生成器的 fuzz、幂等购买的示例、混合负载的基准、长跑入口。
- **升级**：更新 pdbgen 即可，不用重新生成代码，没有数据库迁移。


### 2026-12-23 第三轮审查：隔离级别写明、批量查询的参数重名、两处测试误判

过程和数据见 [tasks/2026-12-23-third-review.md](tasks/2026-12-23-third-review.md)。

- **运行时**：BEGIN 写明 `ISOLATION LEVEL READ COMMITTED`（第 3 节）。以前用库、角色的默认值，被改成 REPEATABLE READ 时，等到咨询锁之后读到的是旧数据。往返次数不变。
- **生成代码**：`batch="true"` 的参数名和前面的列重名时接着加 `s`，以前生成出来编不过；前面的列叫 `len`、`nil` 时报错（第 4 节）。已有的生成代码不变。
- **测试**：连接有没有留在池里改用 pgxpool 新建连接的次数判断，不看后端 PID；往返测试里"该失败却成功"以前会漏掉。
- **升级**：更新 pdbgen 即可，不用重新生成代码，没有数据库迁移。


### 2026-12-23 减少往返：BEGIN 和加锁合并、普通表的 InsertAll、按一组值查询、交互次数统计

过程、数据和没有采用的方案见 [tasks/2026-12-23-round-trips.md](tasks/2026-12-23-round-trips.md)。

- **运行时**：
  - 拿咨询锁的语句和 BEGIN 一次发出（第 3 节），加锁的 Procedure 少一次往返；`LockTime` 因此包含 BEGIN。
  - `Stats` 新增 `DBCalls`、`Statements`（3.3）；配了 `slowSQLMs` 时，慢的 `Procedure` / `Query` 记一条日志，带交互次数（3.4）。
  - 事务结束后再用 `dbctx.SQLTxFromCtx` 的结果会 panic；以前返回 `pgx.ErrTxClosed`。
- **生成代码**：普通表新增 `InsertAll`、`ListByIds`；`<index>` 新增属性 `batch="true"`（第 4 节）。`Insert` 按值拷贝出来的对象会 panic。
- **升级**：重新生成代码。


### 2026-12-23 第二轮审查：主键 0、缺失的唯一索引、被吞掉的冲突、值拷贝、重复声明

过程和证据见 [tasks/2026-12-23-second-review.md](tasks/2026-12-23-second-review.md)。不兼容旧的生成代码，升级后必须重新生成。

- **运行时**：
  - 查到、插入得到主键是 0 的行时返回 `dbctx.ErrZeroID`；以前这样的行绕过身份表和锁的核对，不持锁也能改。
  - 业务 `recover` 了 `ErrRowChanged` 时事务仍然回滚；以前照常提交，盖掉别人的修改。
  - 本事务插入的行再次查到时换成库里的值；以前一直是插入时的值。
  - COMMIT 报 `08007`、`40003` 时返回 `ErrCommitUnknown`；以前当成确定没有提交。
- **生成代码**：实体多一个指向自己的指针，改按值拷贝出来的副本会 panic；以前改了不落库，也没有提示。
- **genbean**：写文件之前检查重复声明；bean 名不能变成 Go 关键字、内置名字、导入的包名。
- **genddl**：要新建的名字被占用时报错；`CREATE TABLE` / `CREATE INDEX` 去掉 `IF NOT EXISTS`；部分索引的条件逐字比较（以前 `NOT (a AND b)` 会被当成 `NOT a AND b`）；加列时提醒可能是改名。

### 2026-12-23 示例挪进 internal/example

- 根目录的 `pdb.xml`、`ptable/`、`example/` 挪进 `internal/example/`：别的项目导入会编译不过，不会把自己的 `ptable` 错导成 pdbgen 的。框架的接口不变。

### 2026-12-23 事务边界、身份表、生成器校验、日志的正确性改造

- **运行时**：
  - 标记了删除的实体再 `SetXxx` 会 panic，提交后也不会变回"新对象"被重新插入（以前 `FlushDone` 清掉了 `loaded` / `deleted`）。
  - 再次查到同一行时换成新值，或者返回新的 `ErrRowChanged`（2.2）；以前一律返回第一次读到的旧值。
  - `fn` 返回后、COMMIT 前检查 ctx，到期、取消时回滚；`Query` 也检查。以前没有 SQL 报错就会照常提交。
  - COMMIT 时 PostgreSQL 报 `ERROR`、COMMIT 没发出去时按回滚处理；以前都算 `ErrCommitUnknown`。
  - 拿已经结束的事务的 ctx 再用会 panic；以前注册的钩子、登记的修改静默丢掉。
- **生成器**：公共校验挪到 `readxml.Check`，genddl 也用；genbean 不覆盖手写文件；genddl 报出 INVALID、定义不同、在别的表上的同名索引，给已有的表加 identity 时接上序列（第 4 节）。
- **日志和统计**：只配 `slowSQLMs` 时日志不再带参数，单条和 Batch 限长（3.4）；`Stats` 新增 `HookTime`、`HookPanics`（3.3）。
- **接口**：`dbctx.Transaction` 的 `AddCachedRecord` 多返回一个 error，新增 `Ended`；业务代码不直接用它。
- **配置**：连接池的三个时间从秒改成毫秒，属性改名为 `poolMaxConnLifetimeMs` / `poolMaxConnIdleTimeMs` / `poolHealthCheckPeriodMs`。
- **升级**：`pdb.xml` 里这三个属性改名、值乘 1000（旧名字会报不认识的属性）；重新生成代码（`SetXxx` 的检查在生成代码里）。示例的 `user_red_envelope` 改成 `lock="uid"`。

### 2026-12-23 `lock` 必须写明；更正超时后服务端的行为；整理已知缺口

- **改了什么**：普通表的 `<table>` 没写 `lock` 时 genbean 报错，不归哪把锁管的表写 `lock="none"`（`readxml.NoLock`，2.8）。示例的 `user` 表写成 `lock="id"`。
- **更正**：以前写着"ctx 到期时 pgx 不发 CancelRequest"，不对：pgx（v5.11.0）关连接时会在后台发。第 3 节已改，新增 `TestTimeoutCancelsServerStatement`。角色级 `statement_timeout` 仍然要设，用来兜底。
- **已知缺口**：savepoint、bigint key 空间这两条是有意的取舍，挪到 2.7；"多把锁的顺序"删掉，一个事务只有一把锁。
- **影响范围**：运行时行为不变。升级后重新生成时，没写 `lock` 的普通表要补上；写 `lock="none"` 生成的代码和以前没写时一样。

### 2026-12-22 文档改成默认直连

- 只改文档：第 1 节的连接方式改成默认直连、兼容 pgBouncer 的事务池；README 的本地环境换成 PG 18 直连，原来的 pgBouncer 命令和 SQL 挪到 [pgbouncer.md](pgbouncer.md)。

### 2026-12-22 支持向量列

- **改了什么**：`<variable>` 的 `type` 新增 `vector(N)`（4.2）；`dbctx` 新增 `Vector`、`NewVector`、`ColumnVector`；genddl 建表、核对维数；SQL 日志截短向量。
- **影响范围**：没有向量列的表生成的代码不变。
- **验证状态**：pgvector 0.8.7 / PG 18 上测过插入、修改、回滚、最近邻查询、genddl 重跑无事可做；200 条随机的 1024 维向量存取逐位相同，最近邻的结果和 Go 里精确算的一致。库里没装 pgvector 时这两个连库测试跳过，设了 `PDBGEN_REQUIRE_DB=1` 也一样。

### 2026-12-22 去掉过度的检查

- **去掉的**：
  - `readxml` 里拼错属性名时的提示（`suggest`、编辑距离）：报错里已经有行号和写错的属性名。
  - genbeans 检查不同的表生成同一个包级名字（`checkDeclarations`）：编译时会报重复声明。
  - genbeans 检查文件名带平台后缀（`buildsEverywhere`）：没有人这样起表名。
  - `dbctx.Descending`：`Desc` 直接返回 `Ordered`，写两次 `Desc` 和写一次一样。
  - `Config` 里负数报错：负数当没写，`CommitTimeout` 也一样（用默认的 30s）。
- **留着的**：写错了不报错或者很难查的检查，比如不认识的属性、标识符超过 63 字节、索引重名、分区列的范围。
- **影响范围**：原来能用的写法都不变，生成代码不变。

### 2026-12-22 报错和日志改成英文

- **改了什么**：运行时、两个生成器、模板里所有的报错、panic、日志、命令行参数说明，以及 genddl 输出的注释，都改成简单的英文。代码注释和文档还是中文。
- **影响范围**：只有文字变了，错误类型、SQLSTATE、什么时候报错都不变。按中文文字匹配错误的代码要改（本来就应该用 `errors.Is` / `errors.As`）。生成代码里 `Insert` 的 panic 文字也变了，重新生成后才是英文。
- 顺带改正：改别的锁保护的行时，旧提示说"把几个 key 都写上"，但 `AdvisoryLock` 只收一个 key，英文版去掉了这句。

### 2026-12-22 慢 SQL 日志、耗时统计、分区表的 InsertAll

- **改了什么**：
  - `pdb.xml` 新增 `slowSQLMs`（`Config.SlowSQL`）：达到它的语句记 Warn，失败的记 Error，不需要打开 `showSQL`（3.4）。
  - `Stats` 新增 `ProcedureTime`、`LockTime` 两个耗时分布（3.3）。
  - 分区表生成 `InsertAll`，几行一次往返（4.1），`dbctx` 新增 `InsertRows`。
- **为什么**：以前线上变慢时看不出慢在哪：日志只能全开或全关，统计只有次数。插入 20 行要 20 次往返。
- **影响范围**：没配 `slowSQLMs` 时日志不变。普通表的生成代码没有新方法。
- **验证状态**：`go vet`、全量测试（连库）、`-race ./dbpool` 在本地 PG 18 直连通过。不记日志时，最小的 Procedure 还是 73 次分配。

### 2026-12-22 支持按时间分区的只追加表

- **改了什么**：`<table>` 新增 `<partition variable="..." days="..." start="..."/>`，这种表的 `<primaryKey variable>` 可以写几列（`readxml.Table.Partition`、`PrimaryKey.Variables`、两个生成器共用的 `readxml.CheckPartition`）。genddl 建 `PARTITION BY RANGE` 的父表并核对分区键，读库时跳过分区、读得到父表的索引。genbeans 给它用单独的模板（`appendTemplate`）。`dbctx` 新增 `CreatePartitions`、`PartitionedTable`、`Select.Between`、`CheckPartitionRange`、`InsertRow`、`PanicAppendOnly`；`SelectTable.PK` 从 `string` 改成 `[]string`。语义见 4.1。
- **为什么**：分区表的主键必须带分区列，而 pdbgen 只接受 int64 自增主键，使用方只能整张手写：建表、建分区、读写各写一遍，genddl 也核对不到。做成只追加，是因为现有的用例都不改行；支持修改要让身份表、UPDATE、DELETE 都带上分区列。方案比较见 [tasks/2026-12-22-partition-table.md](tasks/2026-12-22-partition-table.md)。
- **影响范围**：没写 `<partition>` 的表，生成代码只有 `SelectTable.PK` 那一行变了，语义不变；用了 Select 链的项目升级后要重新生成，否则编不过。
- **验证状态**：`go vet`、`PDBGEN_REQUIRE_DB=1 go test ./...`、`CGO_ENABLED=1 PDBGEN_REQUIRE_DB=1 go test -race ./dbpool` 在本地 PG 18 直连通过。新增的集成测试覆盖：genddl 建父表、挂上分区后无事可做、加列、分区方式不符报错；`CreatePartitions` 的边界、补缺、6 个并发、改 `days` 以后接着建；别的事务写着父表时建分区不用等（换成 `PARTITION OF` 这个测试会失败）；每种查询的结果和 EXPLAIN 扫到的分区；只追加和回滚；漏写范围编不过；范围写反、单位传错 panic。
- **未验证**：PG 18 以外的版本；经过 pgBouncer；分区很多、数据量大时的执行计划。

### 2026-12-21 生成 Select 链：索引上的范围、排序、LIMIT 查询

- **改了什么**：生成器按主键和普通索引的前缀生成 `Select(ctx)` / `SelectBy<等值列>(ctx, …)` 入口和每一步的类型（`Where<列>`、`And<列>`、`OrderBy<列>`），`dbctx` 新增 `Select` / `Ordered` / `Descending` / `Limited`（`Desc`、`Limit`、`List`、`First`）和 `CheckNoPendingDelete`：带 LIMIT 的查询在本事务有这张表还没落库的删除时 panic。
- **为什么**：用的项目手写了一批"某个序号之后"、"一段时间之内"、"按某列排序"的查询（expservergo `ext_sync.go` 的 6 个函数，十几处调用），每条都要自己记得写 `CheckPredicate`。查询条件不写进 pdb.xml（pdb.xml 只描述表），用词照 SQL，写错尽量在编译期报。过程和否决的写法（pdb.xml 里写查询、`dbctx.Clause` 参数、可选参数）见 [tasks/2026-12-21-range-query.md](tasks/2026-12-21-range-query.md)。
- **影响范围**：重新生成后 `ptable` 只多出方法和类型，现有方法不变；pdb.xml、`readxml`、`gen/ddl` 不变。`CheckNoPendingDelete` 只由 Select 链调用，现有查询的行为不变。入口方法名重复的 schema 重新生成会报错。
- **验证状态**：`go vet`、`PDBGEN_REQUIRE_DB=1 go test ./...`、`CGO_ENABLED=1 PDBGEN_REQUIRE_DB=1 go test -race ./...` 在本地 PG 18 直连通过；新增 `dbctx/select_test.go`（9 种范围组合 × DESC × LIMIT、分支、误用 panic）、`TestGenerateTableSelect`、`ptable/select_misuse_test.go`（十种写错的链编不过）、`dbpool/select_test.go`。SQL 和第一版 `ListBy…OrderBy…` 相同，用 PG 18 在 15 万行的临时表上 EXPLAIN 过（结果在任务日志里）。
- **未验证**：经过 pgBouncer 的执行计划；expservergo 的 integration 测试（要连它的本地库）。

### 2026-12-09 SQL 日志改用 pgx tracer

- **改了什么**：`showSQL` 打开时在 `New` 里给连接挂 `sqlTracer`（`pgx.QueryTracer` + `pgx.BatchTracer`），删掉包在 `SQLTx` 外面的 `loggingSQLTx` / `loggingRow` / `DB.wrap` 和 `transaction.logSQL`。
- **为什么**：包装层在 `Query` 一返回就记日志，这时行还没读：执行中的错误记成了 INFO 成功，结果大的查询 `cost` 偏小（实测三行各 9000 字节、共 300ms 的查询记成 105ms）。tracer 在 `Rows` 关闭时才回调。
- **影响范围**：只影响 `showSQL` 打开时的日志，事务语义、生成代码和公开 API 不变。多记的：读行时的错误、手写 SQL 自己发的 Batch、BEGIN / COMMIT 的失败。少记的：`ErrRowNotFound` 不再出现在 `sql batch` 的 `err` 里（错误照样返回）。从日志的调用栈找业务位置的项目要多跳过 pgx 的帧（expservergo 的 `common/logging/caller.go`）。
- **验证状态**：本地 PG 18.7 直连，`go vet`、`PDBGEN_REQUIRE_DB=1 go test ./...` 通过；新增 `TestShowSQL`、`TestBatchLoggedOnce`。`-race` 跑 `./dbpool` 十几遍没有报竞态；`TestSQLErrorIsReturned` 偶尔失败，是到这个库的往返有几十毫秒、BEGIN 就用完了它 50ms 的预算，和这次改动无关。1.2 的分配数重测过，耗时没更新。

### 2026-11-04 服务端事务超时 serverTransactionTimeoutMs（PG 17+ transaction_timeout）

- **改了什么**：`pdb.xml` 新增 `serverTransactionTimeoutMs`（`readxml.Schema.ServerTransactionTimeoutMs`、`dbpool.Config.ServerTransactionTimeout`），配了就在 BEGIN 里多拼一条 `SET LOCAL transaction_timeout`。它必须大于 `transactionTimeoutMs`，否则 `Open` / `New` 报错；负数也报错。`buildBeginSQL` 多了一个参数。
- **为什么**：`transactionTimeoutMs` 只在客户端计时，到期后 pgx 只断开本地连接、不发 CancelRequest，服务端的事务要等到下一条语句或 `statement_timeout`、`idle_in_transaction_session_timeout` 才停。PG 17 有了事务级的 `transaction_timeout`，可以在服务端给事务的总时长兜底。
- **影响范围**：默认 0，不下发，所有现有配置的行为都不变。只有 PG 17+ 的库可以配：PG 14 上下发的话，每个事务都会因为 42704 失败。服务端超时是断开会话，所以只做兜底，客户端预算仍然是主要的超时机制。
- **验证状态**：`go build` / `go vet` / `PDBGEN_REQUIRE_DB=1 go test ./...`，在本地 PG 14 上通过，新增的集成测试按版本跳过；临时起了 PG 18 容器，直连跑 `TestServerTransactionTimeoutEndsSlowTransaction` 通过（25P04，约 0.34s）。另用 psql 在 PG 18 上确认：`SET LOCAL` 从设置时开始计时，事务里的空闲也算。
- **未验证**：经过 pgBouncer 时客户端看到的错误：pgBouncer 可能转发 25P04，也可能直接断开客户端连接。

### 2026-11-03 查询不再分 Get / Select：按 ctx 取连接
- **改了什么**：
  - `dbctx.QuerierFromCtx` 换成 `ReaderFromCtx(ctx, db)`：在事务里返回本事务，在 `dbpool.Query` 里返回连接池，都不在时 panic，库名检查不变。
  - 生成器不再生成 `SelectById` / `SelectByXxx` / `SelectListByXxx` / `Select<Method>` / `SelectList<Method>` / `SelectAll`；`GetByXxx` / `ListByXxx` / `GetAll` 改用 `ReaderFromCtx`，事务里、`dbpool.Query` 里都能调。`SQLTxFromCtx` 只留给 `Insert` 和手写的写操作。
  - example 的 `redenvelope.Get` 不再按 readonly 分派两个方法。
- **为什么**：Get / Select 两套方法要使用方先判断"现在在不在事务里"再选名字，手写查询（使用方的 `ext_*.go`）也要每条写两份、选两种取连接的函数，已经出现过写漏 `CheckPredicate` 的。原来禁止事务里用连接池，是怕从池里另取连接读到旧值；在事务里改用本事务的连接，这个问题就不存在了。返回的实体能不能改本来就由 `GetOrAddCachedRecord` 按 ctx 决定，误改照样 panic。
- **影响范围**：`Select*` 方法和 `dbctx.QuerierFromCtx` 删了，使用方重新生成后要把调用改成 `Get*` / `List*` / `GetAll`、`ReaderFromCtx`，不改编不过。行为上的变化：`GetByXxx` 等在 `dbpool.Query` 里不再 panic；`Select*` 在事务里的 panic 随方法一起没了。`dbpool.Query` 在事务里照旧返回 `ErrInTransaction`。
- **验证状态**：`go vet`、`PDBGEN_REQUIRE_DB=1 go test ./...` 通过（本地 PG）。`TestQuerierFromCtx` 换成 `TestReaderFromCtx`（Query 里用连接池；事务优先于外层 Query 的连接池；都不在时 panic），`TestWrongDB` 改测 `ReaderFromCtx`，生成器测试加了"不再生成 Select"。`-race` 没跑。`Work/MechAlMond/pdbgen` 和 `Dev/pdbgen` 是同一份改动；go_pg_test 还没同步（它用 `../pdbgen`，即 Dev 那份，重新生成、改调用之前编不过）。

### 2026-11-03 一个进程连多个库；连错库当场 panic
- **改了什么**：
  - `dbpool`：内部的 `db` 导出成 `DB`，新增 `New`；`Procedure` / `WithTx` / `Query` / `Close` / `Stats` 都有句柄上的版本，包级函数转调默认句柄（`active`，仍是 atomic），签名不变。
  - `pdb.xml` 根元素新增 `name`；`readxml.Schema.Name`、`Config.Name`；生成器多生成一个 `pdb.pdb.go`（`const DBName`），表名不能叫 `pdb`。
  - `dbctx.Transaction` 多了 `DBName()`；`WithQuerier(ctx, db, q)`；`SQLTxFromCtx(ctx, db)` / `QuerierFromCtx(ctx, db)` 多了库名参数，对不上时 panic。生成的 `GetById` 先取事务再查缓存。
- **为什么**：expservergo 要把只追加的日志表放进单独的库，同一个进程连两个库；原来的连接池是进程级单例，再 `Open` 返回 `ErrAlreadyOpen`。生成的代码只从 ctx 里取"当前事务"、不认是哪个库的，在一个库的事务里调另一个库的表，SQL 会悄悄发到错的库上。
- **影响范围**：`SQLTxFromCtx` / `QuerierFromCtx` 的签名变了，手写 SQL 都要带上 `DBName`（同一个包里直接写 `DBName`，别的包写 `ptable.DBName`），重新生成后不改编不过。只连一个库、`pdb.xml` 不写 `name` 的项目，`DBName` 是空串，行为不变。
- **验证状态**：`go vet`、`PDBGEN_REQUIRE_DB=1 go test ./...` 通过（本地 PG）。新增 `dbctx.TestWrongDB`、`dbpool.TestSecondHandle`（第二个句柄的事务和查询；在它的事务、查询里碰默认库的表 panic；跨库嵌套返回 `ErrNestedTransaction`）。`-race` 没跑。`Work/MechAlMond/pdbgen` 和 `Dev/pdbgen` 是同一份改动；go_pg_test 还没同步。

### 2026-11-01 生成器：文件名、重名、过期文件、行号；SQL 带 schema；DDL 包在事务里；不提交 exe

- **改了什么**：
  - genbeans：生成文件改名为 `<表名>.pdb.go`；用 go/build 的规则检查文件名不带平台后缀；表名只能是小写 snake_case；解析生成的代码，查出跨表的包级重名；所有表的错误一次报出来，带 `pdb.xml:行号`；内容没变不写；删除不再需要的生成文件（只删第一行是生成标记的）；`genOutput` 相对 pdb.xml 所在的目录（默认 `./ptable`）；dbctx 的导入路径从模块推出来。新增 `TestPtableIsUpToDate`（ptable 是不是最新的、有没有残留）。
  - 生成的 SQL 里表名带 schema（`"public"."user_mail"`）；`schema` 属性默认 `public`（以前不写时 DDL 生成 `CREATE SCHEMA IF NOT EXISTS ""`）。
  - genddl：输出包在 `BEGIN; ... COMMIT;` 里；检查标识符长度和 schema 内重名；`<index>` / `<primaryKey>` 新增 `name` 属性；出错时打印错误、退出码 1（以前 panic）；错误带 `pdb.xml:行号`；连库用 `QueryExecModeExec`。新增真实 PG 上的集成测试 `TestGenerateAgainstDatabase`（临时 schema，测完删掉）——以前建表、改表的路径没有任何自动化测试。
  - 仓库：删掉提交进仓库的 `gen/bean/genbeans.exe`、`gen/ddl/genddl.exe`（历史里有 29 个版本、未压缩约 249 MB；当时的 exe 是在有未提交改动的工作区上编的，只能在 Windows 上用），新增 `.gitignore`（`*.exe`、`.idea/`），`.idea/` 不再纳入版本库（文件留在本地）。生成器改用 `go run ./gen/bean`，用 pdbgen 的项目用 `go get -tool` 登记、`go tool bean` 运行。
- **为什么**：审查时在临时模块里复现：表名 `ab_test` 的生成文件被当成测试文件、整张表从构建里消失；`item_linux` 只在 Linux 编译；`user_mail` 和 `userMail` 生成同名的 `UserMailTable`，生成器报成功、包编不过；`schema="game"` 时 DDL 建在 `"game"` 下而运行时 SQL 不带 schema；65 字节的索引名被 PostgreSQL 截成 63 字节，genddl 从此找不到它。从 pdb.xml 删掉的表，生成文件一直留着照样编译。goxdb 的对应做法是 `.xdb.go` 后缀、清理过期文件、内容没变不写、错误带行号一次报全、黄金文件检查。
- **影响范围**：
  - 用 pdbgen 的项目重新生成后，`ptable` 里的 `<表名>.go` 会被删掉、换成 `<表名>.pdb.go`；表名不是小写 snake_case 的要改名。
  - 生成的 SQL 和 SQL 日志里表名多了 schema。
  - pdb.xml 里 `schema` 不写时按 `public`。
  - genddl 的输出多了 `BEGIN;` / `COMMIT;`；超长的名字要用 `name` 属性起短名字。
  - go_pg_test 的 makefile 用的是它 `bin/` 下拷贝的 exe，不受影响，换成 `go tool` 之前它生成的还是旧格式。
- **验证状态**：`go build` / `go vet` / `PDBGEN_REQUIRE_DB=1 go test ./...` / `-race` 通过，语句覆盖率从 62.5% 到 88%（genddl 的建表、改表、内省从 0% 到覆盖）。在一个只 `replace pdbgen` 的临时模块里验证了 `go get -tool` + `go tool bean -schema app/pdb.xml`：生成到 `app/ptable`，模块能编译。重新生成本仓库的 `ptable`：旧的四个 `.go` 被删掉，新文件和旧文件相比只有 SQL 里的 schema 和上一条的 `Insert`。
- **未验证**：macOS 上的大小写不敏感文件系统（表名限制成小写已经排除了这种冲突）。

### 2026-11-01 表上声明 lock：改别人的行当场 panic

- **改了什么**：`<table>` 新增 `lock` 属性（`readxml.Table.Lock`），值是 bean 里的 int64 变量。写了 `lock` 的表，生成的实体多一个 `foreign` 字段和 `LockKey` / `MarkForeign` 方法（实现新增的 `dbctx.Owned`），`SetXxx` / `Delete` 先检查 `foreign`，panic 走新增的 `dbctx.PanicForeign`。事务记下自己持有的 bigint 锁（`transaction.lockKey`），登记从库里查出来的行时，没持有这一行的锁就 `MarkForeign`。本仓库的 `pdb.xml` 给 `user_mail` 加了 `lock="uid"`。语义见 2.8。
- **为什么**：串行靠 uid 咨询锁，前提是"改哪个玩家的行就持有哪个玩家的锁"，以前只是约定，违反时静默丢更新（审查时复现：A 的锁下改 B 的行，两个事务各 +1，结果只 +1）。一个事务只处理一个玩家，所以这种写法只可能是 bug（锁错了 uid、GM 工具忘了加锁），让它在写的那一行当场失败。考虑过乐观锁（version 列，`UPDATE ... WHERE version = $n`）：它也能发现，但只有真的并发撞上时才报，而且要给每张表加列；这里的检查不改表结构，单线程测试就能抓到。
- **影响范围**：只影响写了 `lock` 的表；没写的表生成代码不变（重新生成本仓库其余三张表，除了上一条的 `Insert` 之外 `git diff` 为空）。`Flusher` 接口不变，`Owned` 是可选接口，旧的生成代码照样能编译。给已有的表加 `lock` 之后，不持锁修改这些表的代码会从静默出错变成 panic。
- **验证状态**：`go build` / `go vet` / `PDBGEN_REQUIRE_DB=1 go test ./...` / `-race` 通过。新增 `dbpool/owner_test.go`（真实 PG）：锁错 uid、不加锁、双 int32 锁、列表查询出来的行都只读，读不受影响，插入的新行可以改，持有对的锁（try 和阻塞）可以改；审查时的丢更新探针改成了回归测试 `TestLostUpdateIsCaught`，现在 A 的修改当场 panic、B 的修改照常提交。生成器的校验和生成内容、实体的状态机各有单元测试。go_pg_test 不改，build / vet 通过。
- **未验证**：无。

### 2026-11-01 事务边界：SQL 错误作为返回值；Goexit 回滚；Config / Open；COMMIT 有上限；pdb.xml 严格校验

- **改了什么**：
  - 错误边界（2.4）：生成代码的查询和 `Insert` 遇到 SQL 错误时以内部的 abort panic 结束，`Procedure` / `Query` 回滚后把错误返回给调用方（带出错语句的缩写），不再往外 panic；业务 panic 和误用照旧回滚后原样重抛。新增 `dbctx.AbortError`、`dbctx.InsertReturning`，生成的 `Insert` 改用后者。预算用 `context.WithTimeoutCause`，超过预算的错误带 `ErrTimeout`。
  - `fn` 里 `runtime.Goexit` 回滚。`Procedure` 的结构改成和 goxdb 的 `once()` 一样：flush 和 COMMIT 在函数体里做，defer 只处理没走到结尾的情况（abort、panic、Goexit），一律回滚。
  - 连接池（第 3 节）：新增 `Config`、`Open`、`SchemaConfig`、`ReadStats` 和 `ErrNotOpen`、`ErrAlreadyOpen`、`ErrInTransaction`、`ErrTimeout`、`ErrCommitUnknown`；`Init` 改为 `Open(ctx, SchemaConfig(schema))`。没写的连接池参数用 pgx 的默认值；负数和矛盾的配置报错。连接池、预算、BEGIN 语句不再是可以随手改的包级变量，而是打开时确定的 `db`（`active` 是 atomic）。
  - COMMIT / ROLLBACK 最多等 `commitTimeoutMs`（默认 30s），COMMIT 等不到结果返回 `ErrCommitUnknown`。`pdb.xml` 新增 `commitTimeoutMs` 属性。
  - 统计（3.3）：`ReadStats` 返回 Procedure 按结果的计数和 pgxpool 的统计。
  - SQL 日志（3.4）：`SetLogger` 改为并发安全；级别不输出时不格式化；带上 ctx；`cost` 不再包含格式化本身的时间；钩子 panic 的日志也走 `SetLogger` 的落点。
  - `readxml`（第 4 节）：改为自己解析 XML，不认识的元素和属性、写不对的值都报错，带行号，一次报全，拼错的属性给提示；`Bean` / `Variable` / `Table` / `PrimaryKey` / `Index` 带上 `Line`，`Schema` 带上 `File`；新增 `ParseSchema`。
  - 仓库：新增 `.gitattributes`（`* text=auto eol=lf`），工作区统一为 LF。`core.autocrlf=true` 时重跑生成器不再让 `ptable` 显示为已修改，`gofmt -l` 也不再报 CRLF。
- **为什么**：审查时用探针在本地 PG 上复现了这些问题：`t.Fatal` / `runtime.Goexit` 会把半截事务**提交**并执行 AfterCommit；预算到期时 `Procedure` 返回 nil 同时往外 panic，调用方分不清超时、断开和 bug，只能 `recover`；`pdb.xml` 漏写 `poolHealthCheckPeriod` 时 `Init` 返回 nil 之后进程崩溃；没 Init 就开事务是空指针；`Init` 两次泄漏连接池；`SetLogger` 和请求并发是数据竞争；COMMIT 在网络半断时无限等；`uniqe="true"` 被悄悄当成非唯一索引。goxdb 的对应做法分别是：Goexit 回滚、内部 abort 在顶层变成返回值、`Config` 零值用默认值、`ErrAlreadyOpen` / `ErrNotOpen`、`Stats()`、带行号的 schema 校验。
- **影响范围**：
  - 生成代码里的 SQL 错误从 panic 变成 `Procedure` / `Query` 的返回值。以前靠 `recover` 接 SQL 错误的调用方要改成看返回值；靠 panic 记日志的（比如 go_pg_test 的 handler）现在走错误分支。
  - 旧版 genbeans 生成的 `Insert` 还是直接 `panic(err)`，能编译、行为和以前一样；重新生成后才改为返回值。查询走的是运行时的 `dbctx.QueryOne` / `QueryList`，不用重新生成就生效。
  - `pdb.xml` 里以前被忽略的拼写错误现在会让生成器和 `Init` 报错，要改正。README 示例里 `<primaryKey name="...">`、`<index name="...">` 的 `name` 属性从来没有生效过，现在也会报错。
  - `dbpool` 的 `Init` / `Close` / `Query` / `Procedure` / `WithTx` / 锁构造器 / `SetLogger` 的签名不变；`Close` 之后再调用返回 `ErrNotOpen`（以前是 pgxpool 的 "closed pool" 错误）。
- **验证状态**：`go build` / `go vet` / `PDBGEN_REQUIRE_DB=1 go test ./...` / `CGO_ENABLED=1 go test -race ./...`（真实 PG，不跳过）通过。新增测试：Goexit 回滚、SQL 错误作为返回值（预算、唯一键冲突）、调用方取消不算超时、Query 的错误边界、Open 的守卫和默认值、坏配置、COMMIT 的上限（用一直不返回的假 `pgx.Tx`）、统计计数、`SetLogger` 并发、级别关掉时不分配，以及 `readxml` 的严格校验。审查时的探针重跑：只写 url 和 poolMaxConns 的 `Init` 不再崩溃。go_pg_test 不改一行，在新版本上 build / vet / test 通过，robot 端到端跑通登录、红包、重放拒绝、免登录、顶号。
- **未验证**：真实网络半断下的 COMMIT 超时（只用假 `pgx.Tx` 测了上限本身）。

### 2026-10-30 支持部分索引

- **改了什么**：`index` 新增 `where`、`method` 属性（`readxml.Index.Where` / `Method`，解析和校验在 `readxml.ParseWhere`）。genbeans 按 `method` 生成 `List<Method>` / `SelectList<Method>`（unique 时 `Get<Method>` / `Select<Method>`），内部查询函数 `queryWhere<Method>`，条件常量写进 SQL，条件列进 `CheckPredicate`；模板支持没有参数的查询。genddl 生成带 `WHERE` 的索引，内省时读 `pg_get_expr(indpred, indrelid)` 并按 `normalizePredicate` 比较条件。
- **为什么**：expservergo 重启时要按 `worker_enabled = true` 恢复 worker，只有少数行满足条件；全列索引既大又不能生成无参的查询方法，手写查询又绕开了生成器。
- **影响范围**：没有 `where` 的索引，生成代码和 DDL 都不变（重新生成本仓库 `ptable`，`git diff` 为空）；普通索引写 `method` 现在会报错。部分索引只支持 bool 和整数条件。
- **验证状态**：`go build/vet/test` 通过；新增 genbeans 部分索引生成和拒绝用例、genddl 的 DDL 生成和条件比较用例（比较用例的 PG 一侧是本地 PostgreSQL `pg_get_expr` 的实测输出）。在 expservergo 的本地库上用临时 schema 跑通：执行 genddl 输出后再跑一次只剩 `CREATE SCHEMA`，`EXPLAIN` 走部分索引。

### 2026-10-28 去掉 sensitive 列

- **改了什么**：删掉 `pdb.xml` 的 `sensitive` 属性（`readxml.Variable.Sensitive`）、生成器的 `sqlArg` / `SQLArgs` 和相关校验、`dbctx.Secret`，以及 SQL 日志里 `'***'` 的分支；生成代码直接传字段值。
- **为什么**：使用方不需要在 SQL 日志里隐去列值，这套机制只增加了复杂度。
- **影响范围**：SQL 日志里原来打成 `'***'` 的列现在打出原值；`pdb.xml` 里残留的 `sensitive` 属性会被 XML 解析忽略，不报错。传给数据库的值和运行时语义不变。**注：2026-11-01 起 pdb.xml 里不认识的属性会报错，残留的 `sensitive` 要删掉。**
- **验证状态**：`go build/vet/test` 通过；重新生成了本仓库的 `ptable` 和 go_pg_test 的 `ptable`。

### 2026-10-28 约定改成约束；精简运行时和生成代码

- **改了什么**：
  - 超时：三个 `SET LOCAL` 拼进 BEGIN，所有事务生效（之前只有加锁的事务才下发）；`transactionTimeoutMs` 同时作为 `dbpool.Query` 回调的预算。
  - 锁：阻塞锁等到 `lock_timeout` 也返回 `ErrAdvisoryLockNotAcquired`（之前是一个原样的 PgError 55P03），和 try 锁拿不到是同一个"忙"信号。
  - 约束：嵌套 `Procedure` 返回 `ErrNestedTransaction`；事务外查出来的实体、事务结束后的实体脱离事务，`SetXxx` / `Delete` panic；改了查询条件列之后再按这些列查同一张表 panic（`dbctx.CheckPredicate`）；`dbctx.AfterCommit` / `AfterRollback` 只能在事务里调用（之前事务外立即执行）；`Insert` 拒绝已经插入过的对象；`pgx.ErrTxCommitRollback` 按回滚处理。
  - 生成器：只接受 int64 自增主键、合法且不冲突的列名、受支持的类型，索引不能重复，一个 bean 只映射一张表；`sensitive="true"` 的列在 SQL 日志里打成 `'***'`。
  - SQL 日志：不再把 SQL 当 `Sprintf` 格式串（`LIKE 'a%'`、取模不再乱码）；`nil` 打成 `NULL`；查不到记 INFO 而不是 ERROR。
  - 精简：删掉 Deprecated 别名、四个 `With*AdvisoryLock*` 薄封装和公开的 `WithTxPrepare`（`Procedure` 是唯一入口）；生成代码去掉 `orig*` 字段、`xxxState` 结构、`loadedXxx`、`ResetToLoaded`、`ResetNew`、`Update` 和每表一个的 `ErrXxxNotFound`（统一为 `dbpool.ErrRowNotFound`），拼 UPDATE 改由 `dbctx.UpdateStmt` 完成，每张表的生成代码减少约一半；`RegisterNew` 合并进 `GetOrAddCachedRecord`（插入前的快照就是回滚目标）；ctx 里 SQLTx 和 Transaction 合成一个值（`dbctx.HasSQLTx` 改名 `InTransaction`）；`dbpool.Transaction` 改为包内类型；锁从 5 种模式 + 接口简化成一个结构体，拿锁只发一条语句；生成器的中间结构从 `readxml` 挪回 `gen/bean`。
- **为什么**：这些问题原来都是"约定"：嵌套事务、事务外改实体、改了再查、ctx 传错都写得出来，而且静默出错（锁自己等自己、修改丢失、查询多行漏行、副作用在提交前发出）。不去兼容这些写法，而是让它们当场失败。精简掉的都是多轮迭代留下来、已经没有调用方的 API。
- **影响范围**：go_pg_test 用到的 API（`Procedure` / `WithTx` / `Query` / 四个锁构造器 / `dbctx.SQLTxFromCtx` / `dbctx.AfterCommit`，以及生成的查询、`SetXxx`、`Insert`）都不变，重新生成 `ptable` 即可；违反上述约束的业务代码会从静默出错变成 panic / 报错。
- **验证状态**：`go build` / `go vet` / `PDBGEN_REQUIRE_DB=1 go test ./...`（真实 PG，不跳过）通过；新增测试覆盖每一条约束、三个超时在加锁和不加锁的事务里都生效、`statement_timeout` 能取消不加锁事务里的慢语句、`Query` 预算、日志格式化和脱敏、生成器的 schema 校验。go_pg_test 重新生成后 build / vet / test 通过，`-tags=live` 的登录 + 红包联调通过。
- **未验证**：`-race`（本机没有 cgo）。

### 2026-10-22 生成 Delete / DeleteById

- **改了什么**：实体增加 `deleted` 状态和 `Delete()` / `IsDeleted()`；`FlushStmt` 在 deleted 时返回 `DELETE`；`FlushDone` 处理删除；`GetById` / `QueryOne` / `QueryList` 过滤已删除记录；生成 `DeleteBy<PK>`（主键为 `id` 时是 `DeleteById`），先 `GetBy<PK>`（缓存优先）再标记；`dbctx.Flusher` 增加 `IsDeleted()`。
- **为什么**：业务需要删除行，同时保持工作单元批量 flush、身份表和 memento 回滚语义。
- **影响范围**：删除延迟到提交前 flush；同一事务内查询看不到已删除行；回滚恢复对象；找不到返回 false；冷行 `DeleteById` 会多一次 `GetBy<PK>` 的 SELECT。
- **验证状态**：`go build/vet/test` 通过；`ptable/delete_test.go` 覆盖 `Delete` / `FlushStmt` / `FlushDone` / 快照恢复；真实 PG 集成测试覆盖提交、缺失、回滚、同事务隐藏、Insert 后删除。
- **未验证**：无。

### 2026-10-20 明确不自动重试

- **决定**：`Procedure` 不内置重试。try 锁拿不到返回 `ErrAdvisoryLockNotAcquired`，由业务返回"稍后再试"或在上层重试；blocking 锁由 `lock_timeout` 限制等待。PG serialization failure / deadlock 由调用方决定是否重跑。
- **为什么**：try 锁本来就是"玩家忙"的业务信号，请求内退避会占住 worker；自动重跑还要求业务幂等并定义每次尝试的钩子语义。
- **影响**：`ProcedureOptions` 不提供 Retry；文档里"重试待实现"的表述统一改成"不自动重试"。
- **验证状态**：无代码变化。

### 2026-10-20 增加事务级内存回滚（memento）

- **改了什么**：`dbctx.Flusher` 增加 `SnapshotState` / `RestoreState` / `ResetNew`；`dbctx.Transaction` 增加 `RegisterNew` / `Rollback`；`WithTxPrepare` 在错误、panic、Flush 失败时先恢复内存对象；生成的 `Insert` 先 `RegisterNew`。
- **为什么**：重试和共享缓存需要失败后内存状态与数据库一致；之前只有单对象 `ResetToLoaded`。
- **影响范围**：错误 / panic / Flush 失败路径恢复对象；COMMIT 结果不确定时不回滚内存、不执行钩子；成功路径不变。嵌套 savepoint / 部分回滚仍未实现。
- **验证状态**：`go build/vet/test` 通过；单元测试覆盖快照恢复、多对象、新建对象 `ResetNew`；真实 PG 集成测试覆盖加载后修改回滚、panic 回滚、Insert 回滚、AfterRollback 钩子看到恢复后的值、多对象回滚。
- **未验证**：嵌套 savepoint / 部分回滚；重试由调用方决定，不在框架内。

### 2026-10-20 增加 Procedure 统一入口

- **改了什么**：新增 `dbpool.Procedure(ctx, ProcedureOptions, fn)`、`ProcedureOptions`、`LockSpec` 和四个锁构造器；`WithTx` / 四个 `With*Lock*` 改为 `Procedure` 的薄封装；`ProcedureOptions.Timeout` 可以给单次 Procedure 加预算。
- **为什么**：把事务入口、锁、超时收敛到一个 xdb 风格的 `Procedure`；以后调整入口策略只需要改这一处。
- **影响范围**：现有入口行为不变；Phase 4 不重试，`fn` 仍然只执行一次；`Timeout` 与全局预算取更早；COMMIT 不受预算影响。
- **验证状态**：`go build/vet/test` 通过；真实 PG 集成测试覆盖 try 锁冲突、Timeout 体现在 ctx deadline、旧 `WithTryAdvisoryLock` 薄封装。
- **未验证**：阻塞锁的等待/超时行为依赖 `lock_timeout`，没有单独测试；自动重试不是目标。

### 2026-10-20 引入事务级缓存记录（身份表）

- **改了什么**：`dbctx.Transaction` 用 `GetCachedRecord` / `AddCachedRecord`（对应 xdb 的 `getCachedTRecord` / `addCachedTRecord`）替代 `Register`；新增 `dbctx.GetOrAddCachedRecord`，`QueryOne` / `QueryList` / 生成代码的 `Insert` 都走它；`dbpool.Transaction` 维护 `(表名, 主键) -> Flusher` 的缓存记录表。
- **为什么**：同一事务里同一行被两条查询路径各查一次会得到两个对象，提交时两条 UPDATE 各写各的绝对值，后写的静默覆盖先写的。之前用 panic 守卫；现在直接解析到同一个对象，既消除静默丢数据，也消除对业务写法的限制。命名对齐 xdb 的 `getCachedTRecord` / `addCachedTRecord`。
- **影响范围**：`GetByXxx` / `ListByXxx` / `GetAll` 在事务内返回规范对象；`GetById` 命中身份表时不再发 SELECT；唯一索引查询仍先 SELECT 再解析；`Identity()==0` 的对象不进表，`Insert` 回填后登记；非事务路径不变；`Update()` 仍绕过事务缓存。`Transaction.Register` 保留为 Deprecated 别名。
- **验证状态**：`go build/vet/test` 通过；单元测试覆盖命中、同指针、不同行、Identity=0、回填主键后登记、未命中；真实 PG 集成测试覆盖索引查询 + 主键查询返回同一指针、列表 + 单行查询返回同一指针、跨事务不共享。
- **未验证**：暂无。

### 2026-10-20 增加 AfterCommit / AfterRollback

- **改了什么**：`dbctx.Transaction` 增加 `AfterCommit` / `AfterRollback`；`dbpool.Transaction` 保存并在提交/回滚后按注册顺序执行；新增 `dbctx.AfterCommit` / `dbctx.AfterRollback` 注册入口；`WithTxPrepare` 在 COMMIT 成功、回滚完成后的对应时点执行钩子。
- **为什么**：发包、事件、RPC 等外部副作用不能在 COMMIT 之前发出；业务失败时要能发失败通知。参考 xdb 的 `ppostWhileCommit` / `ppostWhileRollback` 和 aotu_gs 的 `sendMsgWhileCommit`。
- **影响范围**：钩子同步执行；没有事务时立即执行；COMMIT 结果不确定时两个钩子都不执行；单个钩子 panic 只记日志，不影响后续钩子和事务结果。钩子 ctx 去掉 SQLTx/Transaction 和取消/超时，保留调用方值。
- **验证状态**：`go build/vet/test` 通过；单元测试覆盖事务外立即执行、事务内委托、注册顺序、只执行一次、panic 隔离；集成测试在真实 PG 上通过（提交后可见、回滚后不可见、panic 路径回滚、钩子 panic 不影响提交）。
- **未验证**：COMMIT 返回错误（结果不确定）时两个钩子都不跑——这条没有自动化测试，靠代码审查。

### 2026-10-20 命名统一：TX→SQLTx，Transaction

- **改了什么**：`dbctx.TX` → `dbctx.SQLTx`，`TxFromCtx` / `TxFromCtxOptional` / `WithTx` / `HasTx` 同步改名；`dbctx.UnitOfWork` / `dbpool.UnitOfWork` → `Transaction`；`NewUnitOfWork` → `NewTransaction`；文件 `dbpool/uow.go` → `dbpool/transaction.go`。旧名保留为 Deprecated 别名，方便外部代码过渡。生成模板同步改名并重新生成 `ptable/*.go`。
- **为什么**：`UnitOfWork` 这个名字不够直接；`Transaction` 与 xdb 的术语一致。SQL 事务和业务事务工作集是两层不同的东西，`SQLTx` 明确前者，`Transaction` 留给后者。
- **影响范围**：只改名，不改运行时语义、flush 时机和 panic 行为。`dbpool.WithTx` / `WithTxPrepare` 作为事务入口保留原名。
- **验证状态**：`go build ./...`、`go vet ./...`、`go test ./...` 通过（含真实 PG 集成测试）。重新生成 `ptable/*.go` 时顺带同步了模板中已有的表名 quote，属于之前模板与生成物的漂移。
- **未验证**：外部调用方是否使用旧名；旧名别名暂时保留。

### 2026-10-16 引入同一行重复检测

- **改了什么**：`dbctx.Flusher` 加 `TableName() string`；`Transaction` 加 `rows map[rowKey]dbctx.Flusher`，`Register` 在 `(表名, 主键)` 重复时 panic；生成模板加 `TableName()`，重新生成 `ptable/*.go`。
- **为什么**：同一行在一个事务里被两条查询路径各查一次会得到两个对象，提交时两条 UPDATE 各写各的绝对值，同一列被改两次时后写的静默覆盖先写的——这是框架里唯一会静默丢数据的场景。把它变成响的。
- **影响范围**：只影响事务内的查询路径（`GetXxx`）；`SelectXxx` / `Query` 非事务路径不登记、不检测。`Flusher` 是接口，加方法会波及所有实现——当前实现只有生成代码，已同步重新生成。
- **验证状态**：`dbpool/transaction_test.go` 用最小 Flusher 替身覆盖检测逻辑（重复行 panic、同指针不误报、不同行/不同表不误报、主键为 0 跳过）；`dbpool/duplicate_test.go` 对真实 PG 覆盖端到端行为（混合查询路径触发 panic 且事务回滚、只有一方脏也照样拦、跨事务不误报）。`go vet ./...` 干净。**注：重复行 panic 已在 2026-10-20 被身份表取代，见上一条变更记录。**
- **未验证**：`ListByYyy` 与后续单行查询组合时的检测行为（只有设计推理没有测试）。

### 2026-10-16 放弃事务级身份表（被上面的方案取代）

- **背景**：先做的是"自动修复"版本——`dbctx.InstanceCache` 作为事务级身份表，单行查询包在 `dbctx.Resolve` 里，命中 `(表名, 主键)` 就丢弃新扫出来的对象、返回已有指针，并给 `Flusher` 加了 `Identity()`。
- **为什么撤掉**：它建立在"同一请求会查两次同一行"这个假设上，而按使用方的约定业务代码靠传参传递对象、不会回头再查。为不成立的场景维护身份表、查询包装层和反射判空不划算；而且它只是**修**，违反约定时悄无声息。移除后 `Flusher` 只保留 `TableName()` / `Identity()` 两个给检测用的方法，查询路径 `QueryOne` / `QueryList` 回到原样。
- **保留的部分**：`Identity()`（检测需要判断"是不是同一行"）和它的"主键为 0 表示还没回填"语义。
