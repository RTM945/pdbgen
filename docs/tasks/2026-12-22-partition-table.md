# 调查：支持按时间分区的只追加表

状态：已完成（未提交）
开始：2026-12-22　分支：feat/orderby-query

# 问题

（用户原话）

> 是否要支持分区表，如果支持pdb.xml会改成什么样，是否要支持向量查询，如果支持会变成什么样

（回复：两个都建议支持、都收窄，先做分区表：只做按月分区、只追加的表；向量只加列类型，这次不做。）

# 更新

## 更新 2026-12-22

（原来给 `<partition>` 设计了 `unit` 属性，取 unix / unixMs / ticks，用来把月初换算成分区列的整数值）

> 直接约定为unix时间戳

## 更新 2026-12-22（第二条）

（指出 expservergo 现有的两张分区表存的是 C# ticks，按这个约定不能直接换过来）

> 那是业务你可以不用管，以后改业务时会改掉

## 更新 2026-12-22（第三条）

> 要知道的规则对使用者来说有没有特别要注意的？我的意思是写错的话会编译不过

（回复：编译器拦不住的有几种，最隐蔽的是查询时传错单位，不报错、只返回空结果；建议加运行时检查。）

> 加上检查

## 更新 2026-12-22（第四条）

> 有什么对于性能，内存分配，内存拷贝，可观测性之类的优化

（回复里提了几项，其中和分区表有关的是批量插入：插 20 行要 20 次往返。）

> 先做这几项

> 将各种报错和日志信息都改为简单易懂的英文

（慢 SQL 日志、耗时统计、英文报错不只是分区表的事，记在 design.md 的变更记录里。上文引用的中文报错是当时的样子。）

## 更新 2026-12-22（第五条）

> 分区表倾向于支持自定义周期，请给到配置方案

（回复：`by="month|week|day"` 加 `every="N"`。）

> 我觉得不太好，引入了month week day这种预设方案，我想的是纯周期的或者能配置开始结束时间的，不过我不懂分区表机制，可能我说的不对

（回复：改成 `days="30"` 加可选的 `start`，默认从 1970-01-01 数。）

> 如果不写start，就是从建表的那天开始，写在表名上，周期的信息就是从表名来，然后每隔days创建表吗

（回复：起点改成第一次 CreatePartitions 的 from 那天；周期不从表名读，读库里分区的起止时间。）

> 已经存在的分区表，再建新的是按照当前配置的来，还是不能改，只能按一开始配置的周期来？

（回复：按当前配置，已有的不动，新的接在后面。）

> 可以，按这个方案实现

# 验证 [已确认]

需求类任务：现在 `<partition>` 是不认识的元素，`LoadSchema` 直接报错。做完时要满足：

1. **现有的表不受影响**：仓库的 `pdb.xml` 不改；重新生成 `ptable`，除了 `SelectTable.PK` 的写法之外 `git diff` 为空；原有测试全部通过。
2. **pdb.xml 校验**（单元测试）：分区列不在 bean 里、不是 int64、不在主键里；`by` 不是 month；主键写了 autoIncrement / start / step；唯一索引不含分区列；写了 lock。都报错，带行号。
3. **genddl**（真实 PG 的临时 schema）：建出 `PARTITION BY RANGE` 的父表；再跑一遍无事可做（父表的索引 relkind 是 `I`，以前读不到）；挂上分区之后再跑还是无事可做，分区不被当成表；加列能传到分区；普通表和分区表互换、换分区列都报错；`-base` 推出来的结构和库里读出来的一样。
4. **生成代码**（真实 PG）：`CreatePartitions` 建缺的月、已有的不动、边界是 UTC 月初的 unix 秒、并发调用不报错；写进没有分区的月返回 23514；插入后 `SetXxx` 和再次 `Insert` 都 panic；事务回滚后对象能重新插入；查询结果正确。
5. **分区裁剪**：查询没给分区列范围就编不过；EXPLAIN 只扫给定范围内的分区。
6. **建分区不挡读写**：别的事务正在写父表时，建新月份的分区不用等它。
7. **`-race`** 通过。文档同步 design.md、CLAUDE.md、README。

# 依据

- PG 18 实测（临时 schema，跑完回滚）：主键、唯一索引不含分区列时报 0A000；写进没有分区的范围报 23514；`UPDATE ... WHERE id = $1` 扫每一个分区，带上分区列才只扫一个。
- `gen/ddl` 的 `inspectDatabase` 只读 `relkind = 'i'` 的索引，分区父表的索引是 `I`；它把分区也当成普通表读进来。
- `dbctx.UpdateStmt`、模板里的 `DELETE`、身份表的 key、`InsertReturning` 都按单个 int64 自增主键写。
- expservergo 的两张分区表（`chat_message`、`schedule_history`）都只插入和查询，不改行；主键都是复合主键，没有自增列。

# 方案

- No.1 只追加的分区表：复合主键，没有身份，不生成 UPDATE / DELETE [已确认]
- No.4 周期改成 days + start，去掉 by="month" [已确认]
- No.2 分区表和普通表一样能改能删，UPDATE / DELETE / 身份表带上分区列 [已否决]
- No.3 pdbgen 只管建父表和建分区，读写照旧手写 [已否决]

## No.1 只追加的分区表

pdb.xml：

```xml
<table name="chat_message" bean="ChatMessage">
    <primaryKey variable="uid,npcId,seq,createdAt"/>
    <partition variable="createdAt" by="month"/>
</table>
```

- 分区列是 int64，存 unix 秒；每个 UTC 自然月一个分区，名字是 `<表名>_YYYYMM`。
- 插入之后不能改：`SetXxx` panic；不生成 `Delete`、`GetAll`、`lock`。清旧数据是删整个分区，由人执行。
- 实体照样实现 `dbctx.Flusher`（`Identity` 恒为 0、`FlushStmt` 恒为空），所以查询、回滚恢复都走现有的路径，运行时的事务部分不用改。
- **查询必须给分区列的范围**，否则会扫每一个分区。做成编译期约束：Select 链的入口如果没有给分区列等值，下一步只有 `<分区列>Between(from, to)`（SQL 的 BETWEEN，两头都包含）；`ListByXxx` 的索引不含分区列时，参数末尾多出 `<分区列>From, <分区列>To`。
- 建分区：`XxxTable.CreatePartitions(ctx, from, to time.Time) []string`，在事务里调，返回新建的分区名。

建分区的 SQL 有两种写法，差在实现上：

- `CREATE TABLE ... PARTITION OF`：要拿父表的 ACCESS EXCLUSIVE 锁，要等所有正在读写父表的事务结束，等的时候后来的读写也排在它后面。
- `CREATE TABLE ... (LIKE 父表)` 再 `ATTACH PARTITION`：父表只要 SHARE UPDATE EXCLUSIVE，不挡读写。选这个。

几个实例同时建：先不加锁查一次缺哪些月，没有缺的就返回（平时都走这里）；有缺的，`LOCK TABLE 父表 IN SHARE UPDATE EXCLUSIVE MODE`（这个锁和自己冲突，正好串行，又不挡读写，也不占咨询锁的 key），再查一次，然后建。

### 改动

- `readxml`：`Table.Partition`；`<primaryKey variable>` 可以写几列；`CheckPartition` 是两个生成器共用的校验。
- `gen/ddl`：父表带 `PARTITION BY RANGE`；读库时跳过分区、读出分区键和父表的索引；分区键对不上报错；分区名也算进长度和重名检查。
- `gen/bean`：分区表用单独的模板 `appendTemplate`，查询方法和 Select 链两段和普通表共用。
- `dbctx`：`SelectTable.PK` 改成 `[]string`；新增 `Select.Between`、`InsertRow`、`PanicAppendOnly`、`CreateMonthPartitions`。
- 测试：`dbpool/testdata/partition` 放单独的 pdb.xml 和生成的代码，schema 是 `pdbgen_partition_test`，测试自己建、自己删。

### 已确认

逐条对 `# 验证`（本地 PG 18 直连）：

1. 仓库的 `pdb.xml` 没改；重新生成后四张表各只有 `PK` 一行不同；原有测试全部通过。
2. `readxml/partition_test.go`、`gen/bean/partition_test.go`、`TestPartitionNames`。
3. `TestGeneratePartitionedAgainstDatabase`。
4. `TestCreatePartitions`（含 6 个并发）、`TestPartitionedTableAppendOnly`。
5. `TestPartitionMisuseDoesNotCompile`；`TestPartitionedTableQueries` 从 SQL 日志取出真正执行的语句做 EXPLAIN，只出现范围内的分区。
6. `TestCreatePartitionsDoesNotBlock`。对照：用 overlay 把实现换成 `CREATE TABLE ... PARTITION OF`，同一个测试等满 1 秒的 `lock_timeout` 后失败（55P03），说明测试抓得到，也说明选 ATTACH 有必要。
7. `-race` 跑 `./dbpool` 通过。文档改了 design.md（2.7、4、4.1、5、7）、CLAUDE.md、README。

测试建的 schema 都由测试删掉，跑完查过没有残留。

8. 后来加的检查（更新第三条）：`dbctx.CheckPartitionRange`，`Between`、`ListByXxx`、`GetByXxx`、等值列含分区列的 Select 入口都经过它。范围写反、值大于 9999 年的 unix 秒时 panic。`TestCheckPartitionRange`、`TestPartitionedTableRejectsWrongUnit`（毫秒传给每一种查询）。
   `from` 是 0 不拦：只有上界的查询要用；代价是扫前面所有的分区，写进了 design.md 4.1。

9. 后来加的 `InsertAll`（更新第四条）：`TestPartitionedTableInsertAll`——日志里只有一个 Batch、第 2 行没有分区时全部回滚并写明第几行、重复和插入过的对象 panic、回滚后能重新插入。

没验证：PG 18 以外的版本、经过 pgBouncer、分区很多时的执行计划。

## No.4 周期改成 days + start，去掉 by="month"

（用户在更新第五条里定的形状。No.1 的其余部分不变，只换"怎么切分区"。）

```xml
<partition variable="createdAt" days="30"/>
<partition variable="createdAt" days="7" start="2026-01-05"/>
```

- `days` 必填，正整数。`start` 可选：`2026-01-05`（UTC 零点）或者 `2026-01-05T00:00:00+08:00`，只决定第一个分区的分界。
- 没有分区时：第一个分区从 `start` 对齐；没写 `start` 就从 `from` 那天的 UTC 零点开始。
- 已经有分区时：从库里读每个分区的起止时间（`pg_get_expr(relpartbound)`），在空着的时间段里按 `days` 接着建：最后一个之后往后接，第一个之前往前接，中间的空档从前一个的结束接着建、最后一段裁短。只建和 [from, to] 有交集的。
- 改 `days` 因此只影响以后新建的，不用搬数据。
- 分区名是 `<表名>_YYYYMMDD`，这一段的第一天。只由分界算出来（离它最近的 UTC 零点那天），不看 `start` 的时区：改了 `start` 也不会让两个分区重名。

### 改动

`readxml.Partition` 的 `By` 换成 `Days` / `Start`；`dbctx.PartitionedTable` 加 `Days` / `Start`，`CreateMonthPartitions` 换成 `CreatePartitions`；genddl 的分区名长度检查从 YYYYMM 改成 YYYYMMDD（和别的表重名的检查后来去掉了：几乎碰不到，撞上时建分区会报已存在）；两个生成器共用的检查加 `days` 范围和 `start` 格式。

### 已确认

`TestMissingPartitions`（第一次、对齐 `start`、往后接、改 `days`、停了很久、往前补、中间空档，每种都核对建完再算什么都不缺）；`TestPartitionStartTime`；`TestCreatePartitions` 连库：空表上 6 个实例同时建、分界前后一秒的行各进各的分区、改成 7 天接着建、有 DEFAULT 分区时返回错误。全量测试和 `-race ./dbpool` 通过（本地 PG 18）。

No.1 里写的 `by="month"`、`_YYYYMM`、`CreateMonthPartitions` 是改之前的样子。

## No.2 分区表能改能删

UPDATE / DELETE 带上分区列，`GetById(ctx, id, createdAt)`，分区列插入后不能改。

### 已否决

没有实现。要动 `Flusher`、身份表的 key、`UpdateStmt` 和 `Insert` 回填；PG 只能保证 (id, 分区列) 唯一，保证不了 id 唯一，而身份表的前提是 id 唯一。目前没有哪张分区表要改行。以后真有需要，在 No.1 上加，不用推翻它。

## No.3 只管 DDL 和建分区

### 已否决

没有实现。省下的是模板，但忘了给分区列范围这个最容易犯的错就没人拦了：扫全部分区的结果是对的，只是越来越慢。
