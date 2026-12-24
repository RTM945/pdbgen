# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## 项目概览

pdbgen 是面向 PostgreSQL 的"代码生成 + 运行时"框架，目标场景是游戏服务端：把 `pdb.xml` 作为数据库表和 Go 结构体的唯一事实来源，生成建表/迁移 SQL 和一套带脏标记追踪、工作单元（Transaction）批量落库的 CRUD 代码。模块名 `pdbgen`，Go 1.27，唯一直接依赖是 `github.com/jackc/pgx/v5`。

运行时的语义承诺（事务、锁、缓存记录/身份表、欠账）记在 [docs/design.md](docs/design.md)：**改了运行时语义要同步改它**，并在它的"变更记录"里留痕。

## 常用命令

```bash
# 构建（两个生成器 + 运行时包）
go build ./...
go vet ./...

# 生成 Go 数据表代码：写入 genOutput 目录（相对 pdb.xml 所在的目录，默认 ./ptable）。
# 改了 pdb.xml、模板或者生成器都要重新生成（TestPtableIsUpToDate 会检查）
go run ./gen/bean -schema ./internal/example/pdb.xml

# 生成 DDL：连接 pdb.xml 里的 url 读库里的真实结构，把 SQL 打到 stdout（不写文件、不执行）
go run ./gen/ddl -schema ./internal/example/pdb.xml > ddl.sql
# 不连库：-base 另一份 pdb.xml（当库里是它建出来的样子，打两个版本之间的增量），-base empty（完整建表语句）
go run ./gen/ddl -schema new/pdb.xml -base old/pdb.xml > ddl.sql    # 两份都要是现在的写法

# 测试。dbpool 的集成测试连 pdb.xml 里那套 PG（见 README 的 docker 命令）：
# 连不上默认 skip；PDBGEN_REQUIRE_DB=1 时直接失败，确认改动真的在库上跑过时用它。
# 平时开发用这个：代码、环境变量和参数都没变的包，go test 直接给出上次的结果（显示 (cached)），不会真的跑，数据库变了它也不知道
go test ./...
# 正式验收（下面的 -race、模型测试、长跑也一样）：都加 -count=1，保证真的跑了一遍。基准和 fuzz 没有缓存，不用加
PDBGEN_REQUIRE_DB=1 go test -count=1 ./...

# 竞态检测需要 cgo 和 gcc（本机是 MSYS2 UCRT64，在 C:\msys64\ucrt64\bin）。改了并发相关的代码一定要跑
CGO_ENABLED=1 PDBGEN_REQUIRE_DB=1 go test -race -count=1 ./...

# 往返次数和网络延迟的影响（TCP 代理加延迟）：-bench RTT；并发：-bench Requests
# 基准（连库）：数字记在 design.md 1.2，改了 Procedure / flush / 日志的路径要重跑并更新
go test ./dbpool ./internal/example/ptable -run '^$' -bench . -benchmem

# 平时的 go test 只跑很短的随机测试。改了事务、身份表、脏标记之后多跑一会儿模型测试（失败时用 PDBGEN_MODEL_SEED 复现），
# 改了模板或校验之后跑 fuzz；长跑带故障注入，时长自己定
PDBGEN_REQUIRE_DB=1 PDBGEN_MODEL_TIME=60s go test ./dbpool -run TestEntityModel -count=1
go test ./gen/bean -run '^$' -fuzz '^FuzzGenerate$' -fuzztime 60s -fuzzminimizetime 20x    # 还有 ./gen/ddl FuzzGenerateDDL、./readxml FuzzParseSchema
# 长跑的 -timeout 比时长多 5 分钟：不写是 10 分钟；写 0 的话真的卡死时没有东西能结束它
PDBGEN_REQUIRE_DB=1 PDBGEN_SOAK=1h go test ./dbpool -run TestSoak -count=1 -timeout 65m -v    # 只核对资产两边相等，发现不了整个请求多做一遍，那个靠 purchase 的 TestPurchaseUnderFaults
```

两个生成器的 `-schema` 默认值是 `./pdb.xml`。`genOutput` 相对 pdb.xml 所在的目录，在哪个目录下运行都一样。不提交编出来的生成器（`.gitignore` 忽略 `*.exe`）：用 pdbgen 的项目在自己的 go.mod 里登记成工具，版本跟着 go.mod 走——`go get -tool pdbgen/gen/bean pdbgen/gen/ddl`，之后 `go tool bean -schema app/pdb.xml`、`go tool ddl -schema app/pdb.xml`。改了模板或运行时接口（`dbctx.Flusher` 等）要重新生成用到 pdbgen 的项目的 `ptable`，否则旧的生成代码编不过（go_pg_test 还在用它 `bin/` 下拷贝的旧 exe）。

源文件一律 LF：`.gitattributes` 是 `* text=auto eol=lf`，`core.autocrlf=true` 的机器上检出来也是 LF，重跑生成器不会让 `ptable` 显示为已修改，`gofmt -l` 也不会因为 CRLF 报文件。Windows 上用 Python 改文件时 `write_text` 要传 `newline="\n"`。

## 代码生成链路

```
pdb.xml ──readxml──┬─> gen/ddl  连库内省 → CREATE/ALTER DDL（包在一个事务里）打到 stdout，人工执行
                   └─> gen/bean 模板渲染 → ptable/<表名>.pdb.go（每个 table 一个文件）
```

- [internal/example/pdb.xml](internal/example/pdb.xml) 同时是生成配置和表结构定义：`bean` 声明字段（Go 类型），`table` 把 bean 映射到表名、主键、索引。运行时参数（连接池、各类超时、`showSQL`、`appName`）也在这里，时长一律是 `time.ParseDuration` 的写法（`5s`、`1m30s`），必须带单位。
- [readxml/](readxml/) 只负责读 `pdb.xml` 和命名转换；生成器的中间模型（`field` / `tableGen` / `queryMethod`）在 `gen/bean` 里。[readxml/parse.go](readxml/parse.go) 自己解析 XML（不用 `encoding/xml` 的 Unmarshal），每个元素的属性表就是允许的全部属性：不认识的元素和属性、写不对的值都报错，带 `文件:行号`，一次报全（design.md 第 4 节）。加属性就是在对应元素的属性表里加一项，结构体（[readxml/xml.go](readxml/xml.go)）同步加字段。
- [gen/ddl/main.go](gen/ddl/main.go) 只做增量：缺的表/列/索引才生成 DDL；已存在的列只做校验（类型不符、XML 要求 NOT NULL 但库里可空 → 直接报错），**不存在任何修改列类型或 DROP 的逻辑**，主键/索引定义对不上也是报错而不是重建。输出包在 `BEGIN; ... COMMIT;` 里。先过 `readxml.Check`（[readxml/check.go](readxml/check.go)，和 genbean 共用的校验：名字、类型、主键、索引、分区、63 字节、重名；只和 Go 代码有关的留在 genbean）。索引拿 `pg_get_indexdef` 整个比，不只比列，部分索引的条件和 `deparsedWhere`（PG 反解的固定写法）逐字比；要新建的名字先过 `checkNameFree`（`Database.Relations` 是 pg_class 里占用的全部名字），语句不带 `IF NOT EXISTS`；不能自动确定怎么改的一律报错。连库用 `QueryExecModeExec`，经过 pgBouncer 也能用。`TestGenerateAgainstDatabase` 在真实 PG 的临时 schema 里跑完整流程（建表、再跑无事可做、加列加索引、定义不符报错），测完删掉 schema；每次建完还核对 `databaseFromSchema`（`-base` 用的、从 pdb.xml 推出来的表结构）和库里读出来的一样（主键自带的唯一索引也算一个索引）。`-base` 不连库：`generate` 是"读库 + `generateFrom`"，`-base` 换成"`databaseFromSchema(旧 xml)` + `generateFrom`"，生成逻辑同一份；`TestGenerateFromBase` 不要库。Go 类型映射：`int64→BIGINT`、`int32→INTEGER`、`int16/int8→SMALLINT`、`string→TEXT`、`bool→BOOLEAN`、`float32→REAL`、`float64→DOUBLE PRECISION`、`vector(N)→vector(N)`（pgvector，没有默认值，只能随建表一起建），非空列生成 `NOT NULL DEFAULT` 默认值（bool 默认 `false`，数值默认 `0`，文本默认 `''`）。
- [gen/bean/main.go](gen/bean/main.go) + [gen/bean/template.go](gen/bean/template.go) 生成 `ptable/<表名>.pdb.go`。模板是 Go 源码里的一个字符串常量，生成后经 `gofmt` 格式化。框架不支持的 schema 在这里直接报错（规则见 [docs/design.md](docs/design.md) 第 4 节），不要为了兼容某种 schema 去放宽它；所有表的错误一次报出来，带 `pdb.xml:行号`。[gen/bean/symbols.go](gen/bean/symbols.go) 在写文件之前解析生成出来的代码，查有没有重复声明，加方法不用另外维护名字表。[gen/bean/output.go](gen/bean/output.go) 负责写文件：内容没变不写；删除输出目录里不再需要的生成文件（第一行是 `header` 的 `.go` 文件），不碰手写文件；要写的文件名被手写文件占着就报错，一个都不写。生成代码导入的 dbctx 路径从 readxml 的导入路径推出来（`dbctxImport`），模块改名不用改模板。

生成代码对表结构的约定：

- 复合索引用逗号分隔写在 `index` 的 `variable` 上（`uid,actId`）。**unique 索引生成单行查询 `GetByXxx`，非 unique 索引生成列表查询 `ListByXxx`**，主键固定是 `GetById` 和 `ListByIds`（先查身份表，只查缺的）。索引写 `batch="true"` 另外生成最后一列给一组值的 `ListByUidConfIds(ctx, uid, confIds)`（`= ANY`），只在业务确实有循环查询时写。一次插几行用 `InsertAll`（一个 Batch）。改 `unique` 会改变生成的 API 形态。
- 范围、排序、LIMIT 查询用 Select 链：`XxxTable.SelectByUid(ctx, uid).WhereSeq(">", since).OrderBySeq().Desc().Limit(n).List()`（`First()` 取一行），入口和每一步的类型按主键和普通索引的前缀生成，只带合法的下一步，写错的链编不过（`internal/example/ptable/select_misuse_test.go`）；运算符写错、`Where` 和 `And` 同一边才在运行时 panic。实现在 `dbctx/select.go`，生成器里是 `selectEntry`。pdb.xml 不写查询，更复杂的照旧手写进 `ext_*.go`。带 LIMIT 时本事务有这张表还没落库的删除会 panic（`dbctx.CheckNoPendingDelete`）。规则见 [docs/design.md](docs/design.md) 第 4 节。
- 部分索引：`<index variable="uid" where="state=0, flag=true" method="PendingByUid"/>` 生成 `ListPendingByUid`（unique 时 `Get` 前缀），`variable` 可省（索引建在主键上，查询无参数）。`where` 只支持 bool 和整数列，常量写进 SQL 而不是 `$n` 参数（否则规划器用不上部分索引）。规则见 [docs/design.md](docs/design.md) 第 4 节。
- `<table lock="uid">`：每一行由 key 等于这一列的值的 bigint 咨询锁保护，生成的实体实现 `dbctx.Owned`，事务没持有这把锁时查出来的行只读（`SetXxx` / `Delete` panic）。普通表必须写明：归某个玩家的写锁的列，不归哪把锁管的写 `lock="none"`，都不写时 genbean 报错；分区表不写。规则见 design.md 2.8。
- 分区的只追加表：`<partition variable="createdAt" interval="720h"/>`（可选 `start`），分区列是 int64、约定存 **unix 秒**，`interval` 一个分区（24h 的整数倍，最多 87840h；genbean 换成天数写进 `PartitionedTable.Days`），接着库里已有的分区往后切。主键可以写几列、必须含分区列、不能自增；插入后不能改、不能删；没给分区列等值的查询必须给范围（Select 链的 `CreatedAtBetween(from, to)`、`ListByXxx` 末尾的两个参数），漏写编不过，写反或者不是 unix 秒时 panic（`dbctx.CheckPartitionRange`）。一次插几行用 `InsertAll`（一次往返）。genddl 只建父表，分区由服务调 `XxxTable.CreatePartitions(ctx, from, to)` 建（`dbctx/partition.go`）。模板是 `appendTemplate`，查询和 Select 链两段（`queriesTemplate` / `selectsTemplate`）和普通表共用。规则见 [docs/design.md](docs/design.md) 4.1。
- 其他表的主键必须是 `int64` 且 `autoIncrement="true"`：不出现在 INSERT 的字段列表里，靠 `RETURNING id` 回填，也不参与 UPDATE。`primaryKey` 的 `start` / `step` 生成 `START WITH` / `INCREMENT BY`；只影响 identity 首次创建，已存在的 identity 不会被自动修改。
- SQL 里的表名带 schema（`"public"."user_mail"`，`schema` 属性默认 `public`），和 DDL 建表的位置一致，不依赖连接的 search_path。`TableName()` 仍然是不带 schema 的表名（身份表的 key、日志和错误信息）。
- 表名只能是小写字母开头的 snake_case：它同时是 SQL 表名、文件名和 Go 名字的一部分。
- `internal/example/ptable/` 下的 `<表名>.pdb.go` 全部是生成产物，不要手改；改结构要改 `pdb.xml`、必要时改模板，然后重新生成并提交。`internal/example/ptable/delete_test.go`、`internal/example/ptable/select_misuse_test.go` 是手写测试，`internal/example/ptable/testdata/selectmisuse/` 是后者编译的故意写错的包（在 testdata 里，`./...` 不碰）。
- 向量列：`type="vector(1024)"`，只写不读（只有 `SetXxx([]float32)`，查询不带它），最近邻查询手写、参数用 `dbctx.NewVector`（例子 `dbpool/testdata/vector/ptable/ext_user_memory.go`）。规则见 [docs/design.md](docs/design.md) 4.2。它的连库测试（`TestVectorColumn`、`TestVectorAgainstDatabase`）要库里装了 pgvector，没装就跳过，`PDBGEN_REQUIRE_DB=1` 也不会失败；改了向量相关的代码要在装了的库上跑。`dbpool/testdata/vector/` 改了模板也要重新生成。
- `dbpool/testdata/partition/` 是分区表集成测试（`dbpool/partition_test.go`）用的 pdb.xml 和生成代码，schema 是测试自己建、自己删的 `pdbgen_partition_test`。改了模板也要重新生成它（`TestPtableIsUpToDate` 一起检查）：`go run ./gen/bean -schema ./dbpool/testdata/partition/pdb.xml`。

## 运行时架构

### 脏标记 + 事务工作集（[dbctx/](dbctx/)、[dbpool/transaction.go](dbpool/transaction.go)）

生成的结构体是"当前值 + dirty 位掩码 + 三个状态位（loaded / deleted / detached）+ 指向自己的指针 self（认出按值拷贝的副本）"（见 [user_red_envelope.pdb.go](internal/example/ptable/user_red_envelope.pdb.go)）：

- `SetXxx` 值没变就不置脏位，变了就 `dirty |= 1<<n`；实体脱离事务、是按值拷贝的副本时 panic，写了 `lock` 的表在本事务没持有这一行的锁（`foreign`）时也 panic。getter 只读当前值。生成器按 bean 字段顺序给除主键外的列分配位。
- `dbctx.Flusher` 是运行时看到的实体：`TableName()` / `Identity()` 给出行的身份（`Identity` 为 0 表示主键未回填）；`FlushStmt()` 在未 `loaded` 时返回空，`deleted` 时返回 `DELETE`，否则用 `dbctx.UpdateStmt` 拼**只含脏列的 UPDATE**；`FlushDone()` 只清脏位（不清 `loaded` / `deleted`：删掉的对象不能再用）；`SnapshotState()` / `RestoreState()` 就是整条结构体拷贝（`self` 除外）；`DirtyColumns()` 给 `CheckPredicate` 用；`Detach()` 让实体脱离事务。
- 查询路径（`dbctx.QueryOne` / `QueryList`）在返回前调 `dbctx.GetOrAddCachedRecord`：事务里解析成当前事务的缓存记录，事务外标记为脱离事务。`Insert` 也走它：发 SQL 前登记一次（拍"插入前"的快照，回滚就恢复成它），主键回填后再登记一次（进身份表）。
- **同一事务里一行只有一个缓存记录**：按 `(TableName(), Identity())` 解析，命中就返回已有对象（xdb 的 `getCachedTRecord` / `addCachedTRecord`）。`GetById` 先查身份表，命中不发 SELECT；索引查询先查库再解析，查之前用 `dbctx.CheckPredicate` 确认条件列没有未落库的修改。再次查到时库里的值变了：没改过的对象换成新值，改过的返回 `ErrRowChanged`（`transaction.refresh`），业务 recover 了也会回滚（`transaction.conflict`）。库里主键是 0 的行返回 `dbctx.ErrZeroID`：0 表示"还没插入"。细节见 [docs/design.md](docs/design.md)。
- 事务按登记顺序收集实体，提交前把所有修改合并成一个 `pgx.Batch` 一次往返发出；UPDATE / DELETE 没命中任何行返回 `dbpool.ErrRowNotFound`。任何一条失败都整体回滚。业务代码只管 `SetXxx`，落库在提交前统一处理。
- 删除：`Delete()` 标记删除；`DeleteById` 先 `GetById`（缓存优先）再标记，找不到返回 false；查询过滤已删除的行；提交前 flush 成 `DELETE`。
- 事务失败（错误 / panic / flush 失败 / COMMIT 确定没有提交，见 `notCommitted`）时恢复所有快照，再回滚 SQLTx，最后跑 AfterRollback。COMMIT 结果不确定时不回滚内存，也不跑钩子。无论哪种结局，事务结束后登记过的已加载实体都脱离事务。
- 外部副作用（发包、RPC、事件）用 `dbctx.AfterCommit(ctx, fn)`，失败通知用 `dbctx.AfterRollback(ctx, fn)`，只能在事务里注册。钩子同步执行、按注册顺序；钩子 ctx 不带事务和取消/超时。

### 约定即约束：用错就 panic / 报错

框架不为不支持的写法做兼容，而是让它们当场失败（完整列表见 [docs/design.md](docs/design.md) 2.7）。改代码时保持这个方向：新发现的坑优先加约束，而不是加兼容机制。

- 查询（`GetByXxx` / `ListByXxx` / `GetAll`）事务里、`dbpool.Query` 里都能调，连接由 `dbctx.ReaderFromCtx` 按 ctx 取：事务里查出来的能改，Query 里查出来的只读；两边都不在时 panic。`Insert` 和手写的写操作（`dbctx.SQLTxFromCtx`）只能在事务里。`dbpool.Query` 在事务里调用返回错误（事务里直接查就是）。手写的只读查询也用 `ReaderFromCtx`，一条查询只写一个方法。
- 嵌套 `Procedure` 返回 `ErrNestedTransaction`；改脱离事务的实体 panic；改了查询条件列再按它查同一张表 panic；`Insert` 一个已经插入过的对象 panic。
- 同一事务里先查后改。

**回调里 panic 是错误传播方式，事务边界把它变成返回值**（同 goxdb 的 `abort`）：生成代码的查询和 `Insert` 遇到 SQL 错误时经 `dbctx.fail` 以 `*abort` panic 结束，`Procedure` / `Query` 接住它（`dbctx.AbortError`），回滚后把错误返回给调用方。回调里不需要逐个检查 SQL 错误，调用方用 `errors.Is` / `errors.As` 分类（23505、`ErrTimeout`、`context.Canceled`）。业务自己的 panic 和误用的 panic 不是 abort，回滚后原样重抛。新增会执行 SQL 的生成代码，出错时要走 `dbctx` 的辅助函数（`QueryOne` / `QueryList` / `InsertReturning`），不要在生成代码里直接 `panic(err)`。

### 事务与咨询锁（[dbpool/procedure.go](dbpool/procedure.go)）

`dbpool.Procedure(ctx, ProcedureOptions{Lock, Timeout}, fn)` 是事务的唯一入口（`WithTx` 是不加锁的简写）：拒绝嵌套 → 取当前连接池（没打开返回 `ErrNotOpen`）→ 加预算（`context.WithTimeoutCause(..., ErrTimeout)`）→ `BEGIN ISOLATION LEVEL READ COMMITTED`、配了的 `SET LOCAL` 超时、拿咨询锁一次往返发出（`DB.begin`，[dbpool/sqltx.go](dbpool/sqltx.go)）→ 创建事务放进 ctx → 执行 `fn` → flush → COMMIT，提交成功后执行 AfterCommit。结构和 goxdb 的 `once()` 相同：正常路径在函数体里走完，`ended` 置位；defer 只处理没走到结尾的情况（abort、panic、`runtime.Goexit`），一律回滚（恢复内存 → ROLLBACK → AfterRollback）。`d.failed` 给没提交的结果计数，并给预算到期造成的错误套上 `ErrTimeout`。

- `statement_timeout` / `idle_in_transaction_session_timeout` / `lock_timeout` 拼进 BEGIN（不带参数的 Exec 走简单协议，多条语句一次往返），所有事务都生效。隔离级别也写明在 BEGIN 里，不用库的默认值、不做成配置：等到咨询锁之后要读到前一个持有者提交的数据，靠的就是 READ COMMITTED（`TestLockWaitReadsCommitted` 守着）。
- `transactionTimeout` 是客户端预算，同时管 `Procedure` 和 `dbpool.Query` 回调，超过返回 `ErrTimeout`（调用方自己取消、到期时不带它，见 `overBudget`）。预算是协作式的：不打断回调，回调返回后、COMMIT 前看 `ctx.Err()`，到期就回滚。ctx 到期时 pgx 关掉连接，并在后台发 CancelRequest 让服务端的语句停下（`TestTimeoutCancelsServerStatement` 守着），但不保证送达，兜底靠 `statement_timeout`；`Query` 没有事务，兜底要用角色级 `statement_timeout`。`serverTransactionTimeout`（PG 17+，默认 0 不下发）把 `transaction_timeout` 也拼进 BEGIN 给服务端兜底，超时是断开会话，所以必须大于 `transactionTimeout`（`poolConfig` 校验，比较原始时长）。这四项只在拼 BEGIN 时换成毫秒、向上取整（`ceilMillis`），超过 PostgreSQL 的上限 2147483647ms 时 `poolConfig` 报错；其余时长保留原始精度。COMMIT 用 `context.WithoutCancel(ctx)`：一旦发出去就必须等到结果，避免"不知道到底提交没有"导致重试重复发放；但最多等 `commitTimeout`（默认 30s），等不到返回 `ErrCommitUnknown`，不回滚内存也不跑钩子。PostgreSQL 明确报 `ERROR`、或者发之前连接就断了的，按回滚处理（`notCommitted`）；不要用 `pgconn.SafeToRetry` 判断，发出去之后断开它也是 true（`TestCommitResponseLost` 守着）。
- 事务由自己的 `sqlTx` 管，不用 `pgx.Tx`：`BeginTx` 不返回语句的结果，拿不到 try 锁的结果。`Commit` / `Rollback` 都把连接还回池，没能结束事务的当场断开（`release`）；`TestBeginFailures`、`TestPoolSizes` 守着。它顺便数逻辑交互次数（`Stats.DBCalls`），往返次数由 `TestRoundTrips` 用 TCP 代理核对：改了事务的步骤要跑它。业务查询不能和拿锁写进同一条语句（CTE 的快照在等锁之前就定了，会读到旧值）。
- 锁用 `ProcedureOptions.Lock` 指定：`TryAdvisoryLock(key)` / `TryAdvisoryLock2(ns, id)` 拿不到返回 `ErrAdvisoryLockNotAcquired`；`AdvisoryLock(key)` / `AdvisoryLock2(ns, id)` 会阻塞等待（受 `lock_timeout` 限制，等超时同样返回 `ErrAdvisoryLockNotAcquired`）。try 锁失败是正常的"玩家忙"信号，业务直接返回稍后再试，不要在请求内退避重试；框架也不自动重试。key 的语义框架不关心，bigint 形式约定只给 uid 用。
- 这套锁是用来替代 `SELECT ... FOR UPDATE` 做玩家级串行的（README 有说明：玩家请求用 try 版，GM/RPC 写请求用阻塞版，只读请求走非事务的 `Query`）。
- 包级函数用默认句柄：`dbpool.Open(ctx, Config)` / `dbpool.Init(ctx, schema)`（= `Open(ctx, SchemaConfig(schema))`）打开，打开后的参数在 `DB` 里只读，默认句柄存在 `active`（atomic）。再连别的库用 `dbpool.New` 开句柄，方法和包级函数同名；每个库的 `pdb.xml` 写不同的 `name`，生成成包里的 `DBName`，`dbctx.SQLTxFromCtx` / `ReaderFromCtx` 按它检查 ctx 里的事务、连接池是不是这个库的（design.md 第 3 节）。已经打开时再开返回 `ErrAlreadyOpen`。`Config` 的零值字段用 pgx 的默认值，只覆盖写了的。`Close` 必须排在服务优雅关闭**之后**，否则会把在途请求打死在半路；之后可以再 `Open`（测试里的 `reopen` 就是这样换配置的）。`DefaultQueryExecMode` 是 `pgx.QueryExecModeExec`（extended protocol、不缓存 prepared statement），配合 pgBouncer 的 transaction pooling。
- 不做通用的批量读、预加载、惰性加载、事务内并发查询：业务模块各自按需查，只减少框架自己的往返和单个模块里的循环（docs/tasks/2026-12-23-round-trips.md）。
- `dbpool.ReadStats()`：Procedure 按结果的计数（`procedureCounters`）、Procedure、等锁、钩子的耗时分布（`histogram`）、pgxpool 的统计（design.md 3.3）。

### SQL 日志（[dbpool/logger.go](dbpool/logger.go)）

`slowSQL` 大于 0 时，达到它的语句记 Warn、失败的记 Error，不需要打开 `showSQL`（记不记、什么级别都在 `sqlTracer.level`）。`showSQL="true"` 时给连接挂 pgx 的 tracer（`sqlTracer`），每条语句记一条 message 为 `sql` 的日志（成功 Info / 失败 Error，查不到不算失败），一个 Batch 合并成一条 `sql batch`；BEGIN / COMMIT 慢了或失败才记（带着加锁的 BEGIN 照常记），ROLLBACK 不记；慢的 Procedure / Query 另记一条 `slow procedure` / `slow query callback`，带交互次数（`logSlow`）；`$1` 占位符会被替换成真实字面量（`nil` 是 `NULL`），方便直接粘到 psql；没打开 `showSQL` 时只记模板，参数是玩家的数据，不进日志（`TestLogHidesArguments` 守着）。单条 8 KB、一个 Batch 50 条封顶。日志等结果读完、`Rows` 关闭才记：执行中的错误要读行时才出现，不要改回在 `Query` 返回时记（`TestShowSQL` 守着）。先用 `Enabled` 看级别会不会输出，不会就不格式化（`TestLogSkipsDisabledLevel` 守着）；日志带调用方的 ctx。日志落点用 `SetLogger` 换，任何时候都能调（`sqlLog` 是 atomic），不设就用调用时的 `slog.Default()`；钩子 panic 的日志也走它。

## 约定

- **atomic 只用在确实有无锁并发访问的地方**（同 goxdb）。现有的四处：`active`（每次 Procedure / Query 都读，只有 Open / Close 写）、`sqlLog`（`SetLogger` 随时写，每条日志都读）、`procedureCounters`（含三个 `histogram`，各个请求 goroutine 并发累加）、`countedPool.calls`（`Query` 的回调可以开几个 goroutine 同时查）。能由锁或单个 goroutine 保护的字段用普通字段：atomic 访问对 `-race` 不可见。新增 atomic 要在字段注释里写明谁在不持锁的情况下访问它。
- **报错、panic、日志、命令行说明用简单的英文**，代码注释和文档用中文。
- **打开之后的配置只读**：要换配置就 `Close` 再 `Open`，不要去改 `DB` 的字段。
- 用 Go 1.27 的写法（写 Go 代码前先跑 modern-go-guidelines 的 `list`）。

## 已知缺口

见 design.md 第 5 节。有意不做的（部分回滚、自动重试、一个事务多把锁）在 2.7，不算缺口。

## 参考实现

[internal/example/logic/redenvelope/red_envelope.go](internal/example/logic/redenvelope/red_envelope.go) 展示了推荐的业务写法：业务结构体内嵌 `*ptable.Xxx` 加一个 `readonly` 标志，`Get` 调 `GetByXxx`（事务里、Query 里都行），查不到时构造新实体并 `Insert`，之后所有修改只调 `SetXxx`；校验放在最前面，失败就返回错误让整个 Procedure 回滚。它有不连库的单元测试（跨天刷新、次数上限），业务逻辑可以照这个样子用 `NewXxx()` 建的对象测。

[internal/example/purchase/](internal/example/purchase/purchase.go) 是幂等购买：重复请求、结果未知（`ErrCommitUnknown`）时怎么重试不重复扣钱。它有自己的 `pdb.xml` 和 schema（测试自己建、自己删），改了模板也要重新生成：`go run ./gen/bean -schema ./internal/example/purchase/pdb.xml`。
