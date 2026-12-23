# 第二轮生产级审查与修复

状态：已完成
日期：2026-12-23　基准：`0e284aa`

约束：不兼容旧的生成代码，不加版本号、旧接口包装和运行时检测；P1-03 按要求跳过。

# 1. 总体结论

- **能不能用于在线游戏**：能，前提是用这一版重新生成代码，并按第 6 节查一遍库。
- **适不适合玩家资产、充值、背包、邮件、奖励**：适合单库、一次事务只改一个玩家的场景。充值、发奖的去重要靠业务自己的唯一索引（订单号、请求号），结果不确定（`ErrCommitUnknown`）时要按这个号核对。一次事务同时扣 A 加 B（交易、转账）不在支持范围内。
- **还有没有阻碍**：框架里没有已知的 P0 / P1。没有在真实的线上负载、跨机网络、主备切换下验证过。
- **最危险的三个问题**（都已修）：
  1. 唯一索引的名字被占用时，DDL 执行"成功"但索引没建，同一个请求号能领两次。
  2. 业务 `recover` 了 `ErrRowChanged` 后事务照常提交，盖掉别人的修改。
  3. 库里主键是 0 的行绕过身份表和锁的核对，不持锁也能改。
- **值不值得继续维护**：值得。核心（事务、身份表、锁的核对）代码不多，测试覆盖了各种失败路径。
- **是不是过度设计**：核心不是。Select 链生成的代码偏多，但没有运行时负担（第 4.3 节）。

# 2. 问题处理表

| 编号 | 问题 | 严重程度 | 证据 | 成立 | 处理 | 验证 |
|---|---|---|---|---|---|---|
| P1-01 | id=0 的行绕过身份表和锁 | P1 | 【真实数据库已复现】【已修复】 | 是，【特定使用条件下成立】：自增不会产生 0 | 查到、插入得到 0 时返回 `ErrZeroID` | `TestZeroIDRowIsRejected`、`TestInsertRejectsZeroID` |
| P1-02 | 索引重名，唯一约束静默缺失 | P1 | 【真实数据库已复现】【已修复】 | 是 | 生成时查全部占用的名字；去掉 `IF NOT EXISTS` | `TestNameTakenByAnotherObject` 等 |
| P1-03 | 旧生成代码兼容 | — | — | — | 按补充约束跳过 | — |
| P2-01 | 部分索引条件误判相等 | P2 | 【真实数据库已复现】【已修复】 | 是，只影响手工建的索引 | 和 PostgreSQL 反解的写法逐字比 | `TestPredicateRoundTrip`、`TestPredicateMismatch` |
| P2-02 | INSERT 后和库里不一致 | P2 | 【真实数据库已复现】 | 是，【特定使用条件下成立】：有触发器改同一行 | 再次查到时换成库里的值；其余写进文档，不支持 | `TestInsertedRowTakesQueriedValue` |
| P2-03 | 实体值拷贝丢修改 | P2 | 【真实数据库已复现】【已修复】 | 是 | 实体记住自己的地址，改副本时 panic | `TestCopiedEntityCannotBeModified` |
| P2-04 | COMMIT 报 08007 / 40003 | P2 | 【模拟错误已验证】【已修复】 | 是；PostgreSQL 自己在 COMMIT 时会不会报这两个码，没有复现 | 当成结果不确定 | `TestNotCommitted` |
| P3-01 | 生成的名字冲突 | P3 | 【自动化测试已复现】【已修复】 | 是，以前到编译时才报 | 写文件之前报错 | `TestSymbolConflicts` |
| N-01 | 吞掉 `ErrRowChanged` 仍然提交 | P1 | 【真实数据库已复现】【已修复】 | 是 | 事务记住冲突，一律回滚 | `TestSwallowedRowChangedStillRollsBack` |
| N-02 | 列改名生成 `ADD COLUMN`，数据像清零 | P2 | 【自动化测试已复现】 | 是 | 输出 `WARNING`；不自动改名 | `TestRenameWarning` |
| N-03 | bean 叫 `Type` / `String` / `Context` 时生成的代码编不过 | P3 | 【自动化测试已复现】【已修复】 | 是 | 生成时报错 | `TestBuildTableGenRejects` |
| N-04 | psql 不加 `ON_ERROR_STOP`，DDL 失败时退出码是 0 | P2 | 【真实数据库已复现】 | 是，属于用法 | 写进文档 | 手工执行 |

# 3. 重要修复

## 3.1 主键 0（P1-01）

- **位置**：`gen/bean/template.go:189`（扫描）、`dbctx/context.go:308`（插入）。
- **触发**：用 `COPY`、`OVERRIDING SYSTEM VALUE`、触发器写进 id=0 的行，再用任何查询查到它。
- **根因**：框架用 0 表示"还没插入"，登记时跳过身份表和锁的核对。
- **前后**：以前不持锁把 id=0 的行改成 77，提交成功；现在返回 `dbctx.ErrZeroID` 并回滚。负数主键照常。
- **为什么这样做**：每行一次整数比较。没有加 `CHECK (id <> 0)`：要给每张已有的表加约束、内省也要多认一种对象，换来的只是更早报错。
- **剩余风险**：业务在回调里 `recover` 了它，事务会继续，插入的 0 号行会留在库里；文档要求回调里不要 `recover`。

## 3.2 名字被占用（P1-02）

- **位置**：`gen/ddl/main.go:256`、`:590`。
- **触发**：新表的索引名和 schema 里别的表的索引、表、序列、视图相同。
- **根因**：`CREATE INDEX IF NOT EXISTS` 只看名字，被占用时跳过，只给一条 NOTICE。
- **前后**：以前执行成功，同一个 `req_id` 插入两次都成功；现在生成时报错，写明被什么占着、用哪个属性换名字。生成之后名字才被占的，执行失败（42P07），整个事务回滚。
- **兼容性**：同一份 DDL 不能重复执行了，重来要重新生成。

## 3.3 被吞掉的冲突（N-01）

- **位置**：`dbpool/transaction.go:74`、`dbpool/procedure.go:165`。
- **触发**：改过的行再次查到时值变了，框架以 panic 结束回调，业务的 `recover` 把它接住并返回 nil。
- **前后**：以前库里的 100 被盖成 5；现在返回 `ErrRowChanged`，100 还在。
- **为什么这样做**：一个字段加一次检查。SQL 出错被吞掉时 PostgreSQL 本来就会回滚，不用管；误用的 panic 被吞掉只是那次修改没生效，写进文档。

## 3.4 值拷贝（P2-03）

- **位置**：`gen/bean/template.go:82`、`:108`，`dbctx/context.go:352`。
- **触发**：`e := *Table.GetById(ctx, id); e.SetTotal(12)`，或者结构体按值内嵌实体。
- **前后**：以前提交成功、库里没变；现在 `SetTotal` 当场 panic。
- **方案比较**：先试了让 `go vet` 报（内嵌一个 `NoCopy`），没有运行时开销，但它报不出上面这种最常见的写法（拷贝函数返回值），所以没用。
- **代价**：每个实体多 8 字节，setter 多一次指针比较。`&ptable.Xxx{}` 直接建的对象也不能用了，要用 `NewXxx()`。
- **剩余风险**：分区表的实体不检查：它们只能插入，复制一个新对象再插入是合法的。

## 3.5 COMMIT 错误分类（P2-04）

- **位置**：`dbpool/procedure.go:230`。
- **根因**：以前只要是 `ERROR` 就当成没提交，会恢复内存、执行 AfterRollback（可能给玩家发"失败"）。08007 和 40003 的名字就是"事务结果未知""语句是否完成未知"。
- **剩余风险**：只用构造的错误验证过。

## 3.6 重复声明（P3-01）

- **位置**：`gen/bean/symbols.go:17`。
- **做法**：用标准库解析生成出来的代码，收集声明的名字，重复就报。例如：
  `pdb.xml:4: table "claim": the generated name Claim.SetState is declared twice (table "claim" column "state" on line 4, table "claim" column "setState" on line 4)`
- **为什么这样做**：不用另外维护"会生成哪些名字"的规则，改模板时不会漏；同时删掉了原来只查查询方法名的那段。

## 3.7 INSERT 后的一致性（P2-02）

没有改成 `RETURNING` 全部列：正常的表里返回的就是刚写进去的值，每次插入都要多传一遍，只为了触发器这种不推荐的用法。现在的约定是：`pdb.xml` 里的列不要用触发器、Generated Column 改。

# 4. 独立审查

## 4.1 游戏业务

| 场景 | 结果 | 证据 |
|---|---|---|
| 同一玩家 8 个并发、320 次购买（扣余额 + 发邮件），中途业务错误、panic、取消、连接被断开 | 扣掉的余额等于发出的邮件数，也等于成功次数 | `TestAssetsStayConsistent`，旧代码也能过 |
| 30 个玩家、每人点两次，抢 10 份共 100 | 正好 10 人领到、总额 100、没人领两次 | `TestSharedPacket`，旧代码也能过 |
| 连接池占满 | 预算到期返回 `ErrTimeout`，回调不执行 | 临时探针 |
| 数据库断开全部连接 | 第一次请求报错，之后自动恢复 | 临时探针 |
| 300 次超时（10ms 预算里跑 `pg_sleep(1)`） | 全部返回 `ErrTimeout`；之后没有借出未还的连接，goroutine 数和之前一样 | 临时探针 |
| 关闭时有在途请求 | 等它们做完；新请求立即返回 `ErrNotOpen` | 临时探针 |

- 两个测试都有明确的不变量，但只在单机上跑过。
- **多人抢红包**：示例里只有个人的领取计数，没有承诺多人红包，属于额外业务要求。用 `lock="none"` 的红包表、`AdvisoryLock2(ns, 红包id)` 和 (红包, 玩家) 唯一索引就能写，不用改框架。前提是每个改红包的地方都拿同一把锁，框架不检查。
- **充值订单**：订单号加唯一索引，重复回调会撞 23505。`ErrCommitUnknown` 时按订单号再查，不能直接重发。
- 不写 `transactionTimeoutMs` 时，等连接没有上限，已写进文档。

## 4.2 表结构演进

| 变化 | genddl 的行为 |
|---|---|
| 加列 | `ADD COLUMN ... NOT NULL DEFAULT 常量`，不重写表 |
| 删列、删索引 | 不动库，也不提示 |
| 改列名 | 按加列输出，前面有 `WARNING` |
| 改类型、可空 | 报错，写明为什么不自动改、下一步怎么做 |
| 改唯一、索引列、部分索引条件 | 报错 |
| 加唯一索引，已有重复数据 | 执行时失败，整个事务回滚 |
| 名字超过 63 字节 | 报错 |
| 普通表改成分区表 | 报错，要新建表搬数据 |
| 默认值不同 | 不检查：INSERT 总是给出全部列，默认值用不上 |

## 4.3 过度设计

| 机制 | 分类 | 解决什么；删掉会怎样 |
|---|---|---|
| 身份表 | 必须保留 | 同一行两个对象互相覆盖，静默丢修改 |
| `lock` 核对 | 必须保留 | 忘拿锁只在并发时才丢数据，测试发现不了 |
| 内存快照 | 必须保留 | 回滚后对象里还是没提交的值 |
| COMMIT 的三种结果 | 必须保留 | 分不清时会重复发奖 |
| `CheckPredicate` / `CheckNoPendingDelete` | 必须保留 | 改了再查会静默多行、漏行 |
| 值拷贝检查（这次新增） | 保留 | 一个指针；删掉就回到静默丢修改 |
| `Histogram` | 保留 | 39 行，换来不依赖监控库 |
| Select 链按每个前缀生成 | 可以简化 | 写错编不过；但很多入口用不上。没有运行时开销，不急着动 |
| `docs/design-procedure-transaction.md` | 可以简化 | 只剩历史价值，可以移进 `docs/tasks/` |
| 原来的方法名查重、条件归一化 | 已删除 | 被 3.6 和 P2-01 的做法代替 |
| 部分回滚、自动重试、一次多把锁、按月分区 | 暂时不需要 | 没有业务在用 |
| 触发器、回调里 `recover`、跨 goroutine 用事务 | 只需文档约束 | 每种都加检查不划算 |

历史兼容逻辑：运行时里没有找到；生成器里只剩一处旧文件名的说明，已删。

## 4.4 第一轮修复的回归检查

删除后的生命周期、`Procedure` / `Query` 超时、锁的归属、READ COMMITTED 下的再次读取、COMMIT 失败、生成器不覆盖手写文件：对应的测试全部还在，全部通过。只发现 N-01 这一处遗漏。

# 5. 测试结果

环境：Go 1.27.4、pgx v5.11.0、PostgreSQL 18.7、pgvector 0.8.7，一次性容器，测完删除。例外：收尾时在本机直接跑了两次 `go test ./gen/ddl`，连到了 `127.0.0.1:5432/gamedb`（本地开发库）。这些测试只在自己建的临时 schema 里操作，跑完就删；事后查过，没有残留。

| 命令 | 结果 |
|---|---|
| `go build ./...`、`go vet ./...` | 通过 |
| `PDBGEN_REQUIRE_DB=1 go test ./...` | 376 通过，0 失败，0 跳过（含子测试；改之前 343） |
| 同上加 `-race` | 376 通过，0 失败，0 跳过，没有竞态 |
| 三处 `pdb.xml` 重新生成 | 再跑一次没有差异 |
| 新测试放到旧代码上 | 针对修复的都失败；其中两个部分索引重名的用例只是错误文案变了 |

- **真实库**：身份表、锁、吞掉冲突、值拷贝、DDL 重名、条件比较、资产、红包。
- **模拟**：COMMIT 错误分类（08007、40003、没有发出去）。
- **没有验证**：跨机网络、主备切换、PostgreSQL 18 以外的版本、经过 pgBouncer、长时间压测。

## 性能

新旧程序在同一个容器里交替跑 5 轮，取中位数，4 个 CPU。

| 场景 | 改之前 | 改之后 | 往返 |
|---|---|---|---|
| 最小的 Procedure | 0.742ms，72 次分配 | 0.744ms，72 次 | 4 |
| 加 try 锁 | 0.946ms，87 次 | 0.916ms，87 次 | 5 |
| 读 100 行 | 0.779ms，58.3 KB | 0.777ms，61.5 KB | 4 |
| 读 1000 行 | 1.319ms，710 KB | 1.317ms，742 KB | 4 |
| 改 100 行 | 2.36ms，144 KB | 2.33ms，148 KB | 5 |
| 改 100 行再回滚 | 0.778ms | 0.796ms | 4 |
| 插入 10 行再回滚 | 2.66ms | 2.69ms | 13 |
| `SetXxx` 写同样的值 | 1.3ns | 1.5ns | 0 |
| 1000 个玩家并发 | 12033 次/秒，P50 1.17ms，P99 4.4ms | 11547 次/秒，P50 1.20ms，P99 4.8ms | 5 |

- 连库的耗时差别都在波动范围内：并发那一行，旧的各轮是 9171～13418 次/秒，新的是 8953～12997。
- 确定变多的是内存：读行时多 5% 左右，来自实体里多的一个指针。分配次数和往返次数没有变。

# 6. 已有项目升级指南

1. **重新生成代码**：必须。`go tool bean -schema ...`。
2. **`pdb.xml`、连接池配置**：不用改。生成器报重复声明或者 bean 名不合法时，按提示改名。
3. **业务代码**，查这几种写法：
   - 按值拷贝实体、按值内嵌、`&ptable.Xxx{}`：改成指针和 `NewXxx()`；
   - 回调里的 `recover`：挪到 `Procedure` 外面；
   - 触发器或 Generated Column 改 `pdb.xml` 里的列：去掉。
4. **数据库迁移**：表结构没有变化，不用迁移。
5. **执行 DDL 的脚本**：加 `-v ON_ERROR_STOP=1`；不要重复执行同一份 DDL。

**检查主键是 0 的行**（在 psql 里执行，`public` 换成自己的 schema，只读）：

```sql
SELECT format('SELECT %L AS table_name, count(*) FROM %I.%I WHERE %I = 0;', c.relname, n.nspname, c.relname, a.attname)
FROM pg_index x JOIN pg_class c ON c.oid = x.indrelid JOIN pg_namespace n ON n.oid = c.relnamespace
JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = x.indkey[0]
WHERE x.indisprimary AND x.indnkeyatts = 1 AND a.atttypid = 'int8'::regtype AND n.nspname = 'public'
\gexec
```

有的话人工执行 `UPDATE 表 SET id = DEFAULT WHERE id = 0`，引用它的列一起改。

**检查缺失、定义不对的索引**：对着真实的库跑一次 genddl。输出里出现 `CREATE INDEX` / `CREATE UNIQUE INDEX` 就是缺的；报错就是定义不同或者名字被占。补唯一索引前先查重复：

```sql
SELECT 列, count(*) FROM 表 GROUP BY 列 HAVING count(*) > 1;
```

列出全部索引（`indisvalid` 是 f 的要删掉重建）：

```sql
SELECT c.relname, i.relname, x.indisunique, x.indisvalid, pg_get_indexdef(i.oid)
FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid JOIN pg_class c ON c.oid = x.indrelid
JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' ORDER BY 1, 2;
```

**检查触发器**：

```sql
SELECT c.relname, t.tgname, pg_get_triggerdef(t.oid) FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
JOIN pg_namespace n ON n.oid = c.relnamespace WHERE NOT t.tgisinternal AND n.nspname = 'public';
```

**检查生成代码**：重新生成后 `git diff` 里每个实体都有 `self` 字段；`go build ./... && go vet ./...` 通过。

**滚动升级和回退**：这次不改表结构，新旧服务可以同时跑，回退就是换回旧版本。

**expservergo**：在 `chore/pdbgen-require-lock` 的干净副本里换上这一版，重新生成后不改业务代码，`go build`、`go vet` 都通过；没有跑它的测试，也没有动它的工作区。要同步的：

- `go.mod` 指向新版本，重新生成 `app/exp/ptable`；
- `deploy/test/up.sh` 比对表结构时会滤掉所有注释，看不到改名的 `WARNING`，要把 `^-- WARNING` 开头的行也打出来；
- 同一个脚本在找 `-- unused: DROP ...` 注释来提示多余的列，genddl 没有这种输出（git 历史里也没找到），这个提示不会出现。

# 7. 架构评分

满分 10。没有验证过的方面不加分。

| 维度 | 修改前 | 修改后 | 扣分依据 |
|---|---|---|---|
| 架构合理性 | 8 | 8 | 一次事务只能一把锁，跨玩家的操作要业务自己拆 |
| 事务正确性 | 7 | 9 | 改前：吞掉冲突仍提交、两个 SQLSTATE 分错。改后：分类只有模拟验证 |
| 并发安全性 | 7 | 8 | `lock="none"` 的表后写覆盖先写，框架不报 |
| 数据一致性 | 6 | 8 | 改前：0 号行绕过锁、副本丢修改。改后：触发器改的列要靠约定 |
| 代码生成可靠性 | 7 | 9 | 和手写文件重名仍由编译器报 |
| DDL 安全性 | 5 | 8 | 改前：唯一索引会静默缺失。改后：改名只能提醒，大表建索引要手工改语句 |
| 性能设计 | 8 | 8 | 每次插入一个往返；普通表没有批量插入 |
| API 易用性 | 7 | 7 | 规则多，要先读文档 |
| 可维护性 | 8 | 8 | `gen/ddl/main.go` 有 1152 行，偏长 |
| 测试质量 | 8 | 9 | 没有长时间压测和故障切换 |
| 生产可用性 | 7 | 8 | 没有真实线上负载的数据 |
| 复杂度控制 | 7 | 7 | 新增一项检查，也删了两段旧逻辑，持平 |

# 8. 后续建议

- **必须立即做**：业务项目重新生成代码；按第 6 节查 0 号行和缺失的索引。
- **下个版本**：没有必须做的。
- **有真实需求再说**：普通表批量插入（一次请求要插很多行时）；按月分区；向量索引。
- **永远不要加**：自动重试、部分回滚、跨库事务、自动改列类型、自动 `DROP`、关联和懒加载、生成代码的版本协商。
- **已经够好，可以停止优化**：事务边界、身份表、锁的核对、SQL 日志、客户端的分配次数。瓶颈是往返次数，不在这些地方。
