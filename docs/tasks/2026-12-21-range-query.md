# 调查：生成索引上的范围 / 排序 / limit 查询

状态：已完成（No.9 已实现、验证，提交在 feat/orderby-query；未推送）
开始：2026-12-21　分支：feat/orderby-query（从 master 基于 GitHub `1e4ccbc`，即 Dev/pdbgen 同步的远端最新）

# 问题

（在 expagent 会话里提出，原话）

> 如果大部分的数据库请求都要自定义的sql而不能用pdbgen的模板，那还有必要用pendgen吗，还是说pdbgen仍然有优化空间？

（看过 expservergo 的统计和"范围/排序/limit 查询可以生成"的建议之后）

> 先写设计方案

# 更新

## 更新 2026-12-21

> 我不想在pdb.xml中加query，只是做表的定义，结果搞成mybatis了

## 更新 2026-12-21（第二条）

> 6又搞成hibernate了，用的单词能不能更贴近sql一点

## 更新 2026-12-21（第三条）

> 可以，开始实现

（"6"按上下文理解为上一版推荐的 No.5：No.6 是继续手写，没有新的 API；被说像 Hibernate 的是 No.5 的 `After` / `From` / `Before` / `Through` 那套写法。已按 SQL 的词改写 No.5，见该节"措辞的来历"。）

## 更新 2026-12-21（第四条）

> 我看了下例子有点太丑了...ptable.UserMailTable.ListOrderById(ctx, dbctx.Where(">", c1).And("<=", c5).Desc().Limit(3))，where能提出去吗

（已提交 `ad9ef8d`，未推送。）

## 更新 2026-12-21（第五条）

> 然后能推断出参数类型的吧，int32(2)可以优化成2

> 参看最新的go1.27的泛型特性，先给我几个调用的例子我看看再做决定，不要蒙头实现

（No.8 写完日志、还没改代码时被打断。No.8 的写法等用户看完例子再定，见 No.8 的"Go 1.27 能做到哪一步"。）

## 更新 2026-12-21（第六条）

给了 A（一个 Where 收两对、值是 any）、B（每个条件一个 Where）、C（链式）三组例子后：

> ptable.UserMailTable.Select(ctx).WhereId(">", c1).AndId("<=", c5).OrderById().Desc().Limit(3) 这样呢

（回复了三处要定的：末尾要 `.List()` 才查、只给索引列生成方法、组合不对在那一步 panic。）

## 更新 2026-12-21（第七条）

> 查1个也要用List()吗

（回复：末尾 `.First()`，自己加 LIMIT 1、返回 `*T` 或 nil；必须先 `OrderBy…`，不能和 `Limit` 同用，也过 `CheckNoPendingDelete`。）

## 更新 2026-12-21（第八条）

> WhereUid("=", uid) 唯一索引也需要order和first吗

（回复：唯一索引等值查用 `GetByUid`；`Select` 里写成覆盖整个唯一索引的等值查询，推荐 panic、指到 `GetBy…`。）

## 更新 2026-12-21（第九条）

> 按你推荐的来，但规则太多了也会增加心智负担，我其实希望能干掉First和List，因为原生sql没有他们

（回复：让 `OrderBy…` 当执行的一步，`OrderById(dbctx.Desc, dbctx.Limit(3))`。）

## 更新 2026-12-21（第十条）

> 不接受这种改法，OrderById(dbctx.Desc, dbctx.Limit(3))，如果不行就沿用List和First，复杂的sql仍然能写sql直接执行

> 能在编译时就能报错吗

（第二句是开始实现时发来的，还没改代码。回复：等值条件挪进入口 `SelectByUid(ctx, uid)`，按索引生成分阶段的类型，除了运算符字符串和重复的边界，其余都在编译期报错；等用户定。）

# 验证 [已确认]

需求类任务，不是 bug。还没开始实现，下面是做完时要满足的条件。第 0 条两个方案都要满足；第 1～6 条按 No.5 写，选 No.6 时只剩第 0 条、第 3 条里和 limit 有关的两项，以及第 6 条。

0. **pdb.xml 的写法不变**（更新 2026-12-21 的约束）：`readxml` 的属性表和 `xml.go` 都没有改动，仓库的 `pdb.xml` 和 expservergo 的 `pdb.xml` 一个字不改。
1. **单元测试（不连库）**
   - `dbctx.Clause`：9 种边界组合（下界无、`>`、`>=` × 上界无、`<`、`<=`）分别和 `Desc`、`Limit` 组合，拼出的 SQL 片段和参数逐字符合预期；不认识的运算符（`=`、`<>`、`> `）、重复的下界或上界、`Limit(0)` / `Limit(-1)` 都 panic。
   - `gen/bean`：整数结尾的索引、单列索引、主键都生成 `ListBy…OrderBy…`，签名、等值部分的 SQL 和 `CheckPredicate` 的列符合预期；最后一列不是整数的索引、部分索引不生成；新方法名撞上别的包级名字时，`checkDeclarations` 报错。
2. **`TestPtableIsUpToDate`**：不改仓库的 `pdb.xml`，重新生成 `ptable`，测试通过。现有方法的 `git diff` 只有新增，没有修改和删除。
3. **集成测试（`PDBGEN_REQUIRE_DB=1 go test ./...`，加 `-race`）**
   - 开区间和闭区间的边界都对，上下界同时给的也对。
   - 排序列有相同值时按 id 排，顺序稳定；`desc` 时整体倒过来。
   - 返回的行数不超过 limit。
   - 事务里改了 WHERE 或 ORDER BY 用到的列、还没落库，再调这个查询会 panic（`CheckPredicate`）。
   - 带 limit 的查询，在本事务有这张表还没落库的删除时 panic（见 No.1 的"运行时补丁"）。
   - 在事务里查出来的行能改；在 `dbpool.Query` 里查出来的只读。
4. **执行计划**：在灌了几万行的表上 `EXPLAIN` 每种生成的 SQL。只读索引范围内的行，不能扫到范围外（比如这个玩家的全部历史）；带 LIMIT 时读的行数和 LIMIT 相当。手工跑，结果记进本文。
   （实现时把标准从"必须 Index Scan、不能有 Sort"改成了上面这样：行数少、没有 LIMIT 时，规划器按代价选 Bitmap Scan 再排序是对的，排的只是查出来的那些行。详见 No.5 的"已确认"。）
5. **下游验收（真正的目标）**：把 expservergo 手写的 6 个函数（`ListByUidSince` ×3、`ListByUidOrdered`、`ListByUidTimeRange`、`ListByUidStartRange`）删掉，12 处调用改成 `ListBy…OrderBy…`，expservergo 能编过，测试照样通过。另外在 expagent 里写事件记录的"从某个序号往后读"和"最近 N 条"，不用手写 SQL。
6. **文档**：design.md 第 4 节写进新规则，第 7 节加变更记录；CLAUDE.md 的"生成代码对表结构的约定"加一条。

# 依据（读过的代码和数据）

- `gen/bean/main.go` 的 `buildTableGen` / `newQuery`：查询只有两种，主键或索引的**全部列等值**（`col = $n` 用 AND 连起来），加上部分索引的常量条件。生成的 `ListByXxx` **没有 ORDER BY**，也没有 LIMIT。
- `dbctx.QueryList`：扫描后先 `GetOrAddCachedRecord`，再**滤掉已标记删除的行**。所以 SQL 里带 LIMIT 时，本事务删了窗口里的行，返回的行数就少于 limit，但库里其实还有。
- `dbctx.CheckPredicate`：只看 `DirtyColumns()`，而已删除的行 `DirtyColumns()` 返回 0，**待删除的行不在检查范围内**。
- `readxml/parse.go`：节点有 `children`，`<table>` 下的子元素按名字分派（`primaryKey` / `index`），加一种子元素就是在分派里加一个 case、加一张属性表。
- expservergo 的 20 个手写函数里，第 1 类（索引上的范围 + 排序 + limit）有 9 个，约 25 处调用：

| 函数 | 现在的 SQL 要点 | 用到的索引 |
|---|---|---|
| `schedule/summary/syncDeletedRow.ListByUidSince` | `uid = $1 AND sync_seq > $2 ORDER BY sync_seq LIMIT $3` | (uid, syncSeq) |
| `schedule/summary.ListByUid` | `uid = $1 ORDER BY id` | 以 uid 开头的任一索引，再按 id 排序 |
| `schedule.ListByUidOrdered` | `uid = $1 ORDER BY start, id` | (uid, start) |
| `summary.ListByUidTimeRange` | `uid = $1 AND time > $2 AND time <= $3 ORDER BY time, id` | (uid, time) |
| `schedule.ListByUidStartRange` | `uid = $1 AND start >= $2 AND start < $3 ORDER BY start, id` | (uid, start) |
| `chatSummary.ListLatestByUidNpcId` | `uid = $1 AND npc_id = $2 AND favor_event = $3 ORDER BY upto_seq DESC LIMIT $4`，再在 Go 里反转 | (uid, npcId, uptoSeq)，**favorEvent 不在索引里** |

- 调用方会依赖"取 limit+1 条判断还有没有下一页"（`clientsync/msg_clientsync.go:74`），所以 limit 截出来的结果必须可信。那一处是在 `db.Query` 里调的，没有事务，也就没有待删除的行，**现在不受上面 `QueryList` 滤掉已删行的影响**；在事务里带 limit 查才会出问题。

# 方案

- No.1 `<table>` 下新增 `<query>` 元素，where 用小语法，生成器推断由哪个索引支撑 [用户否决]
- No.2 `<query>` 嵌在 `<index>` 里面，索引是显式给定的 [用户否决]
- No.3 不加声明，从每个多列索引自动推出范围和排序查询 [已否决]
- No.4 在 XML 里写 SQL 片段，按 `:name` 取参数（类似 sqlc） [已否决]
- No.5 pdb.xml 不动：每个索引生成一个 `ListBy<等值列>OrderBy<最后一列>` 方法，条件、DESC、LIMIT 用 `dbctx.Clause` 在调用时给，用词照搬 SQL [用户否决]
- No.8 同 No.5，但条件、DESC、LIMIT 改成方法的可选参数：`dbctx.Where(">", a, "<=", b)`、`dbctx.Desc`、`dbctx.Limit(n)` [用户否决]
- No.9 `Select(ctx)` / `SelectBy<等值列>(ctx, …)` 起头的链式查询，按索引前缀生成分阶段的类型，`List()` / `First()` 执行 [已确认]
- No.6 pdb.xml 和生成器都不动，继续手写，只补运行时检查 [未实施]
- No.7 查询声明写在 Go 代码里（`ext_*.go` 的注释指令），生成器读它 [已否决]

用户的约束（更新 2026-12-21）：pdb.xml 只描述表，不描述查询。No.1、No.2 都违反这一点。

按"形状和实现拆开看"回头看 No.3：当初否决它的理由是"边界组合和参数名推不出来，全部生成会让方法数量膨胀"。这条理由只对"每种边界组合各生成一个方法"这种实现成立。如果边界在调用时作为一个值传进去，每个索引就只需要一个方法，这就是 No.5。No.3 的否决理由保留，针对的是它原来那种实现。

No.5 和 No.6 差在调用方看得见的 API 上（生成方法还是手写），请用户选。

## No.1 `<table>` 下的 `<query>` 元素

### 形状

```xml
<table name="schedule" bean="Schedule" lock="uid">
    <primaryKey variable="id" autoIncrement="true"/>
    <index variable="uid, start" unique="false"/>
    <index variable="uid, syncSeq" unique="false"/>

    <query method="ByUidSince"      where="uid, syncSeq > since" limit="true"/>
    <query method="ByUid"           where="uid" order="id"/>
    <query method="ByUidOrdered"    where="uid" order="start"/>
    <query method="ByUidStartRange" where="uid, start >= startFrom, start < startTo"/>
</table>
```

生成出来（签名和 expservergo 现在手写的一致）：

```go
func (t schedule) ListByUidSince(ctx context.Context, uid int64, since int64, limit int) []*Schedule
func (t schedule) ListByUid(ctx context.Context, uid int64) []*Schedule
func (t schedule) ListByUidOrdered(ctx context.Context, uid int64) []*Schedule
func (t schedule) ListByUidStartRange(ctx context.Context, uid int64, startFrom int64, startTo int64) []*Schedule
```

expagent 的事件记录：

```xml
<query method="ByPlayerSince"  where="playerId, seq > since" limit="true"/>
<query method="LatestByPlayer" where="playerId" order="seq" desc="true" limit="true"/>
```

### 规则

属性：

- `method`：必填，大写字母开头。生成 `List<method>`，和现有查询重名报错。
- `where`：必填，逗号分隔的若干项。
  - `col`：等值，参数名就是列名，`col = $n`。
  - `col op param`：范围，`op` 是 `>`、`>=`、`<`、`<=` 之一，参数名写在右边，类型和列一致。
  - 范围最多一列，可以同时有一个下界和一个上界；同一列不能有两个下界或两个上界。
  - 第一版范围列只接受整数列（int8～int64），和部分索引 where 只接受 bool、整数的口径一致，以后要放宽很容易。
- `order`：可选，单列。不写时：有范围列就按范围列排，没有就按主键排。**最后总会补上 `id`**，相同值时顺序稳定（现在手写的都是这么做的）。
- `desc="true"`：可选，所有排序列都倒序。
- `limit="true"`：可选，方法末尾加 `limit int` 参数，SQL 加 `LIMIT $n`。

生成器检查查询能不能由索引支撑（推断，不用写是哪个索引）：

- 存在某个索引（主键算一个单列索引），它开头的 k 列正好是全部等值列（顺序不限）。
- 有范围列或排序列（不是 id）时，它们必须是这个索引的第 k+1 列。
- `order="id"`，或者不写 order 也没有范围列时：只要等值列是某个索引的前缀就行，按 id 排序要在匹配到的行上排一次。注释里写明：适合等值条件本身已经限定在一个玩家这种小集合上的情况。
- 找不到报错，并说出需要的索引：`query ByUidSince: 没有索引能支撑这个查询，需要以 (uid, sync_seq) 开头的索引`。
- 第一版不支持部分索引：部分索引的常量条件要逐字写进 SQL，和 `<query>` 合在一起的规则以后再说。

生成的 SQL 和检查：

- `CheckPredicate` 的列是等值列、范围列、排序列（不含主键）。按库里的旧值排序一样会排错，`ext_sync.go` 的注释已经这么要求，以前要手写、会写漏，现在由生成器保证。
- 参数名不能和生成代码的内部名字（`reservedNames`）、`limit`、同一查询里别的参数重复，也必须是合法的非关键字 Go 标识符。

### 运行时补丁：limit 和待删除的行

带 limit 的查询，先在 SQL 里截，再在 `QueryList` 里滤掉本事务已删除的行，返回的行数会少于实际。调用方拿"少于 limit"当成"没有下一页"时就会出错。三种处理方式：

- (a) 新增 `dbctx.CheckNoPendingDelete(ctx, table)`：本事务有这张表还没落库的删除时 panic，和 `CheckPredicate` 同一个思路，把会读错的写法封死。**推荐。**只有带 limit 的查询调它，没有 limit 的查询多滤掉几行是对的。
- (b) 只在注释里写明。和"约定即约束"的方向不一致。
- (c) 少了就补查。等于在框架里做兼容，而且分页游标会变复杂，不做。

选 (a) 就是运行时语义的变化，要写进 design.md 2.7 和变更记录。

### 覆盖面

expservergo 第 1 类的 9 个函数里，有 8 个能原样替换。`ListLatestByUidNpcId` 换不了：`favorEvent` 不在索引 (uid, npcId, uptoSeq) 里，严格规则会拒绝；它还要在 Go 里反转顺序。可以留着手写，也可以以后加一个"索引外的等值过滤列"（见"待定"）。

### 代价

- `readxml`：新增 `Query` 结构和 `<query>` 的属性表，解析 where 的小语法（放在 readxml，和 `ParseWhere` 放在一起）。
- `gen/bean`：`queryMethod` 加 `Order`、`HasLimit`、`ExtraParams`；`buildTableGen` 加推断和检查；模板的查询函数加 ORDER BY、LIMIT，加 `CheckNoPendingDelete`。
- `dbctx`：新增 `CheckNoPendingDelete`。
- `gen/ddl`：**不用改**。`<query>` 不建索引，只引用已有的索引。

### 改动

无（设计阶段被否决）。

### 用户否决

用户原话："我不想在pdb.xml中加query，只是做表的定义，结果搞成mybatis了"。pdb.xml 的定位是表结构的唯一事实来源，加上查询声明以后，它就成了 MyBatis mapper 那样的查询配置文件。

## No.2 `<query>` 嵌在 `<index>` 里

### 形状

```xml
<index variable="uid, syncSeq" unique="false">
    <query method="ByUidSince" where="uid, syncSeq > since" limit="true"/>
</index>
<index variable="uid, start" unique="false">
    <query method="ByUidOrdered"    where="uid" order="start"/>
    <query method="ByUidStartRange" where="uid, start >= startFrom, start < startTo"/>
    <query method="ByUid"           where="uid" order="id"/>
</index>
```

where、order、limit 的规则和 No.1 一样，只是由哪个索引支撑写在了结构上。

- 优点：读 XML 就知道走哪个索引；不用推断，报错更直接（"不是这个索引的前缀"）。
- 缺点：
  - `order="id"` 这种只用到索引前缀的查询要挂在某个索引下面，挂哪个都行，读的人会以为它和那个索引有关。
  - 主键上的范围查询（比如 `id > since`）没有 `<index>` 可挂，要另开一个位置，或者允许挂在 `<primaryKey>` 下面。
  - `<index>` 从自闭合变成带子元素，现有 pdb.xml 的写法不受影响，但 parse.go 要给 `<index>` 加子元素分派。

### 改动

无（设计阶段被否决）。

### 用户否决

理由和 No.1 相同：查询声明进了 pdb.xml。

## No.3 不加声明，从多列索引自动推出 [已否决]

思路：对索引 (a, b) 自动生成"按 a 等值、按 b 排序"的查询，以及 b 的各种范围查询。

否决理由（针对形状，不是实现）：

- 用到的边界组合（`>`、`>=`、`(start, end]`、`[from, to)`）和参数名（`since`、`startFrom`）只有业务知道，推不出来。全部组合都生成，每个索引会多出十几个方法，API 被淹没。
- 改一个索引会让一批方法悄悄出现或消失，和"改 `unique` 会改变 API 形态"一样，这类意外是现有设计尽量避免的。

## No.4 在 XML 里写 SQL 片段（类似 sqlc） [已否决]

思路：`<query method="ByUidSince" sql="uid = :uid AND sync_seq > :since ORDER BY sync_seq LIMIT :limit"/>`，按 `:name` 取参数。

否决理由：

- 生成器要解析 SQL，才能知道哪些列进 `CheckPredicate`、能不能走索引。解析不全时，要么放过（又回到手写会写漏的老问题），要么拒绝（那就成了 No.1 的小语法，只是写得更长）。
- 能写任意 SQL，就挡不住"不走索引的查询"，和第 2.7 节"用错当场失败"的方向相反。
- 真要写任意 SQL，`ext_*.go` 已经能做到，用不着再在 XML 里开一个口子。

## No.5 pdb.xml 不动：每个索引生成一个 `ListBy<等值列>OrderBy<最后一列>` 方法 [用户否决]

### 形状

pdb.xml 一个字都不改。生成器看到索引 `(uid, syncSeq)`，除了原来的 `ListByUidSyncSeq`（两列都等值）之外，再生成一个方法：前面几列按等值查，按最后一列排序，最后一列的条件、DESC、LIMIT 在调用时给：

```go
// SELECT ... WHERE uid = $1 [AND sync_seq <op> $2 [AND sync_seq <op> $3]] ORDER BY sync_seq [DESC], id [DESC] [LIMIT $n]
func (t schedule) ListByUidOrderBySyncSeq(ctx context.Context, uid int64, c dbctx.Clause[int64]) []*Schedule
```

用词照搬 SQL：方法名里是 `By`（WHERE 等值）和 `OrderBy`；条件值上是 `Where` / `And` / `Desc` / `Limit`；运算符直接写 SQL 的 `>`、`>=`、`<`、`<=`：

```go
dbctx.Where(">", since).Limit(n)       // AND sync_seq > $2 ... LIMIT $3
dbctx.Where(">=", a).And("<", b)        // AND start >= $2 AND start < $3
dbctx.Where(">", a).And("<=", b)        // AND time > $2 AND time <= $3
dbctx.Clause[int64]{}                   // 没有条件，只 ORDER BY
dbctx.Desc[int64]().Limit(n)            // ORDER BY seq DESC, id DESC LIMIT $2
```

expservergo 的调用会变成这样：

| 现在（手写） | 换成（生成） |
|---|---|
| `ScheduleTable.ListByUidSince(ctx, uid, since, limit+1)`（三张表） | `ScheduleTable.ListByUidOrderBySyncSeq(ctx, uid, dbctx.Where(">", since).Limit(limit+1))` |
| `ScheduleTable.ListByUidOrdered(ctx, uid)` | `ScheduleTable.ListByUidOrderByStart(ctx, uid, dbctx.Clause[int64]{})` |
| `SummaryTable.ListByUidTimeRange(ctx, uid, start, end)` | `SummaryTable.ListByUidOrderByTime(ctx, uid, dbctx.Where(">", start).And("<=", end))` |
| `ScheduleTable.ListByUidStartRange(ctx, uid, from, to)` | `ScheduleTable.ListByUidOrderByStart(ctx, uid, dbctx.Where(">=", from).And("<", to))` |

expagent 的事件记录，索引 `(playerId, seq)`：

```go
EventTable.ListByPlayerIdOrderBySeq(ctx, pid, dbctx.Where(">", since).Limit(n)) // 从某个序号往后读
EventTable.ListByPlayerIdOrderBySeq(ctx, pid, dbctx.Desc[int64]().Limit(n))     // 最近 N 条（倒序）
```

措辞的来历：第一版用的是 `RangeBy` + `After` / `From` / `Before` / `Through` / `All`，用户说"又搞成hibernate了，用的单词能不能更贴近sql一点"（更新 2026-12-21 第二条）。那套词是在 SQL 上面另起一套概念（"之后"、"直到"），读的人要在脑子里翻译回 `>`、`<=`。现在的词就是 SQL 本身，读调用处就能写出 SQL。

### 规则

- 哪些索引生成：最后一列是整数类型（int8～int64）的普通索引，unique 的和非 unique 的都生成。单列索引也生成，这时没有等值列（`ListOrderByUid(ctx, c)`，可以按 uid 翻页扫全表）。主键也生成 `ListOrderById(ctx, c)`，用来按 id 分批扫全表，比没有上限的 `GetAll` 安全。最后一列不是整数的、部分索引，第一版都不生成。
- 方法名是 `ListBy<前面几列>OrderBy<最后一列>`，参数是前面几列（等值）加一个 `dbctx.Clause[T]`，`T` 是最后一列的类型。
- `Where(op, v)` / `And(op, v)`：同一个意思，`And` 只是读起来接着写。`op` 只能是 `>`、`>=`、`<`、`<=`，别的字符串 panic（误用当场失败，和框架别处一致；代价是写错要到运行时才发现，测试一跑就能看到）。最多一个下界（`>` / `>=`）和一个上界（`<` / `<=`），重复给 panic。`=` 不收：等值查询用已有的 `ListByXxx` / `GetByXxx`。
- SQL：前面的等值部分是生成的常量；条件、DESC、LIMIT 由 `Clause` 在运行时拼。运算符只能来自上面固定的四个，列名是生成器写进去的常量，不存在注入。SQL 日志里打出来的就是最终 SQL。
- 补 `id` 当第二排序列，最后一列有相同值时顺序也稳定（现在手写的都这样）。在 (uid, col) 索引上，PostgreSQL 会走 Index Scan 加 Incremental Sort，只在相同值之间排序。这一点在验证第 4 条里用 EXPLAIN 确认。
- `CheckPredicate` 的列是全部索引列（不含主键），由生成器写，不会再漏。
- `Limit(n)` 的 n ≤ 0 时 panic（误用）。带 limit 时调用 `CheckNoPendingDelete`（见 No.1 的"运行时补丁"，那部分分析和写法无关，继续有效）。

### 覆盖面

第 1 类的 9 个函数里，能换掉 6 个：`ListByUidSince` ×3、`ListByUidOrdered`、`ListByUidTimeRange`、`ListByUidStartRange`，共 12 处调用要改名。剩下 3 个继续手写：

- `schedule/summary.ListByUid`：按 id 排序，没有对应的索引顺序（见待定 3）。
- `ListLatestByUidNpcId`：`favorEvent` 不在索引里。

expagent 的事件记录，两种读法都能直接用生成的方法。

### 代价（设计时）

- 每个整数结尾的索引多一个方法，主键多一个 `ListOrderById`。重新生成后，现有项目的 `ptable` 会多出这些方法，但没有任何现有方法改名或删除。
- `dbctx` 新增泛型 `Clause[T]`（`Where` / `And` / `Desc` / `Limit`）和拼 SQL 的方法，可以不连库做单元测试。
- `gen/bean`：`queryMethod` 加 OrderBy 相关的字段，模板加一段。`readxml`、`gen/ddl`、pdb.xml 都不改。
- 调用方要改名：从 `ListByUidSince(…, since, limit)` 改成 `ListByUidOrderBySyncSeq(…, dbctx.Where(">", since).Limit(limit))`。也可以留一行的 ext 包装，保住原来的名字。

### 改动

开始前 `git diff > before.patch`；工作区原有改动只有 `pdb.xml` 的端口（6432→5432），没碰。

- `dbctx/clause.go`（新）：
  - `Integer` 约束、`Clause[T]`（下界、上界的运算符和值，`desc`，`limit`）。
  - 构造函数 `Where(op, v)` / `Desc[T]()` / `Limit[T](n)`，方法 `And` / `Desc` / `Limit` / `HasLimit`。
  - `Query(head, where, column, pk string, args ...any)` 拼整条 SELECT：等值条件在前，边界、LIMIT 的参数接着编号；排序列不是主键时补主键当第二排序列。
  - 运算符只收 `>`、`>=`、`<`、`<=`，重复的下界或上界、`Limit(n≤0)` 都 panic。
  - `CheckNoPendingDelete(ctx, table)`：本事务里这张表有 `IsDeleted()` 的记录时 panic。
- `dbctx/clause_test.go`（新）：9 种边界组合 × DESC × LIMIT 的 SQL 和参数，没有等值条件和按主键排序的情况，int32 参数不被转成 int64，误用 panic，`CheckNoPendingDelete`。
- `gen/bean/main.go`：
  - 新增 `orderByMethod`、`orderByTypes`；`tableGen.OrderByMethods`。
  - `buildTableGen` 给主键和每个最后一列是整数、不是部分索引的索引调 `newOrderBy`。
  - 方法名去掉 `List` 后放进 `names`，和别的查询重名就报错（生成器原有的 `checkDeclarations` 只查包级名字，查不到方法）。
  - `reservedNames` 加 `clause`、`args`，它们是新方法的参数名和局部变量。先确认过 expservergo 和本仓库的 pdb.xml 没有这两个列名。
- `gen/bean/template.go`：在 `DeleteById` 前加 `ListBy…OrderBy…` 的模板：
  - 先 `ReaderFromCtx`；
  - 再 `CheckPredicate`（等值列和排序列，排序列是主键时不加）；
  - 带 limit 时调 `CheckNoPendingDelete`；
  - 用 `clause.Query(selectAllXxx, ...)` 拼 SQL，然后 `QueryList`。
- `gen/bean/main_test.go`：
  - 新增 `TestGenerateTableOrderBy`：unique、非 unique、单列、主键、字符串结尾、部分索引各一种。
  - `TestBuildTableGenRejects` 加三条：`clause`、`args` 列名，以及方法名重复。
  - `TestGenerateTableGuardsPredicateColumns` 原来断言只有 1 处 `CheckPredicate`，现在索引多了一个 `ListByUidOrderByActId`，改成 2 处。
  - 实现时踩到一个坑：没有 `variable` 的部分索引没有最后一列，取 `indexFields[len-1]` 越界。改成先判断是部分索引就跳过。
- `ptable/*.pdb.go`：重新生成。`git diff` 只有新增：每张表多一个 `ListOrderById`，`user_mail` 多 `ListByUidOrderByConfId`，`user_red_envelope` 多 `ListByUidOrderByActId`。
- `dbpool/orderby_test.go`（新）：用 `user_mail` 在真实 PG 上测边界、相同值的顺序、DESC、LIMIT 和 `ListOrderById`；事务里可改、`CheckPredicate`、`CheckNoPendingDelete`；`Query` 里查出来的行只读。
- 文档：
  - design.md：2.3 加一条"删了再带 LIMIT 查"，2.7 表格加两行，第 4 节表格加一行并写了规则，内部名字的列表加 `clause`、`args`，第 7 节加变更记录。
  - CLAUDE.md："生成代码对表结构的约定"加一条。
  - README：查询示例加一行。

### 已确认

- 单元测试：`GOWORK=off go test ./dbctx ./gen/...` 通过。
- `PDBGEN_REQUIRE_DB=1 GOWORK=off go test ./...` 全部通过，`TestPtableIsUpToDate` 在内；`CGO_ENABLED=1 PDBGEN_REQUIRE_DB=1 go test -race ./...` 全部通过（本地 PG 18 直连 5432）。
- 验证第 0 条：`readxml/`、`gen/ddl/`、`pdb.xml` 的内容都没有改动（`pdb.xml` 的 diff 只有用户原来的端口）。
- 执行计划（PG 18，临时表 15 万行：500 个普通玩家各约 200 行，加一个 5 万行的大玩家；索引 (uid, sync_seq) 和 (uid, start)）：
  - 大玩家，`sync_seq > $2 ORDER BY sync_seq, id LIMIT 101`：Index Scan 加 Incremental Sort（Presorted Key: sync_seq），实际读 102 行。
  - 大玩家，`ORDER BY start, id`（不加条件）：Index Scan 加 Incremental Sort。
  - 大玩家，`start >= 1000 AND start < 1100 ORDER BY start, id`：Bitmap Index Scan，条件是整个范围，再对查出来的 501 行 Sort。规划器按代价选的，没有扫范围外的行。
  - 最新 n 条，`ORDER BY sync_seq DESC, id DESC LIMIT 20`：Index Scan Backward 加 Incremental Sort。
  - 主键分页，`id > $1 ORDER BY id LIMIT 1000`：主键上的 Index Scan，没有排序。
  - 通用计划（`plan_cache_mode = force_generic_plan`，和 pgx 用 $n 参数执行一致）：since + LIMIT 和最新 n 条都是 Index Scan 加 Incremental Sort。
  - 对比：同一条 since + LIMIT 去掉 `, id`，小玩家上是纯 Index Scan、没有排序节点。补 id 的代价是一个 Incremental Sort（只在 sync_seq 相同的行之间排），换来相同值时顺序确定，保留。
- 下游验收（第 5 条）：
  - 先在一份旧的本地副本（HEAD 747ac56，11-04）上做的，之后搬到 GitHub 最新的 `1e4ccbc`（12-10，expservergo 依赖的就是它）上重新生成、重跑了 vet、`go test ./...` 和 `-race`。两边的差别在 dbpool 的 SQL 日志（12-09 改成 pgx tracer）和 gen/ddl，gen/bean、dbctx 相同；搬过来只有 design.md 的变更记录要合并。
  - 在临时目录里做了一份"12-10 版 + 这次的 6 个文件"，那份的 gen/bean、dbctx、ptable 测试通过。
  - 用 `git archive HEAD` 把 expservergo 导出到临时目录，`go.work` 指向那份 pdbgen，`go tool bean` 重新生成：只多出新方法，`go build ./...` 不改代码就能通过。
  - 删掉 `ext_sync.go` 里的 6 个函数，16 处调用（含测试 4 处、legacy 包 5 处，比设计时数的 12 处多）改成 `ListByUidOrderBySyncSeq` / `ListByUidOrderByStart` / `ListByUidOrderByTime`。`ListByUidStartRange(…, from, math.MaxInt64)` 照原意写成 `dbctx.Where(">=", from).And("<", math.MaxInt64)`。
  - `go build ./...`、`go vet ./app/...`、`go vet -tags integration`（partition、npclife）通过；`go test` 跑了 npclife、gm、legacy（clientsync 没有测试），都通过。
  - 生成的新方法里有一些用不上，比如 `npc_memory` 的 `ListByUidNpcIdOrderByStatus`（按状态值排序）。这是"每个整数结尾的索引都生成"的代价，设计时已经写了。
- **没验证**：
  - expservergo 的 integration 测试：要连它的本地库 exp_v1，没跑。
  - expservergo 的真实 checkout 没改：替换只在临时目录里做过，真要换要等 pdbgen 推到 GitHub、更新 go.mod 的 replace。
  - expagent 的事件表：还没写代码，要等它有了 pdb.xml 再用。
  - 经过 pgBouncer 的执行计划。

临时目录（`pdbgen-up/`、`expsrv/`）和 EXPLAIN 用的都是临时表，库里没有留下东西。

### 用户否决

已提交（`ad9ef8d`，未推送）后，用户看了例子："有点太丑了...ptable.UserMailTable.ListOrderById(ctx, dbctx.Where(">", c1).And("<=", c5).Desc().Limit(3))，where能提出去吗"；接着补了一句"然后能推断出参数类型的吧，int32(2)可以优化成2"（更新第四条）。

问题在调用的形状：一串链式调用塞在参数里，而且 `Clause[T]` 的 T 要和列的类型一致，`int32` 列的字面量要写成 `int32(2)`，没有条件时还要写 `dbctx.Clause[int64]{}`。给了三种形状（链在方法后面、条件直接当参数、不改只把条件放变量），用户选了"条件直接当参数"，见 No.8。No.5 的其余部分（哪些索引生成、方法名、SQL、补 id 排序、`CheckPredicate`、`CheckNoPendingDelete`）不变，验证结果在 No.8 里重跑。

## No.8 同 No.5，条件、方向、行数改成可选参数 [用户否决]

### 形状

```go
ptable.UserMailTable.ListOrderById(ctx, dbctx.Where(">", c1, "<=", c5), dbctx.Desc, dbctx.Limit(3))
ptable.UserMailTable.ListByUidOrderByConfId(ctx, uid, dbctx.Where(">", 2), dbctx.Limit(20))  // conf_id 是 int32，直接写 2
ptable.ScheduleTable.ListByUidOrderByStart(ctx, uid)                                         // 不加条件
```

生成的方法签名是 `ListBy<等值列>OrderBy<列>(ctx, <等值列>..., opts ...dbctx.ListOption)`。

- `dbctx.Where(op, v, [op2, v2])`：一个或两个条件，运算符和 No.5 一样只有 `>`、`>=`、`<`、`<=`，最多一个下界和一个上界。
- `dbctx.Desc`：倒序，当值传，不调用。
- `dbctx.Limit(n)`：行数上限。

### 类型

Go 没有"可选的一对参数"，`Where(">", c1, "<=", c5)` 的第二对只能是 `...any`。所以条件的值都收成 `any`，在 `Where` 里检查是不是有符号整数（`reflect` 的 Int 系列，`int`、`int8`～`int64` 和以它们为底层类型的类型），不是就 panic。代价是写错类型要到运行时才发现，和运算符写错一样，测试一跑就能看到。

用户要的"`int32(2)` 写成 `2`"由此成立：未定类型的常量推成 `int`，`Where` 收下，值原样交给 pgx，PG 按列的类型转换，超出列的范围是查询错误（panic-abort，和别的查询失败一样）。想让编译器按列的类型推断字面量（参数写成 `...ListOption[int32]`、`Where` 泛型）做不到：Go 不会从参数的位置反推 `Where` 的 T，`2` 照样推成 `int`。

`Desc` 和 `Limit` 是什么类型：`ListOption` 是 `func(*listClause)`，`Desc` 本身就是这样一个函数，所以能当值传；包级函数不能被赋值，比用一个包级变量安全。同一个调用里 `Desc`、`Limit` 给两次，或者传了 nil，都 panic。

### Go 1.27 能做到哪一步

在 go1.27.4 上编译试过（临时目录 `g127/`）：

- 1.27 新增的两条和这里有关：方法可以带类型参数；泛型函数当值时，任何赋值场合都能推断类型参数。
- 选项按列的类型写成 `ListOption[int32]`：`dbctx.Desc`（泛型函数当值传）能推出来；`dbctx.Where(">", 2)` 推成 `ListOption[int]`，类型不匹配；`dbctx.Limit(3)` 报"cannot infer T"。调用的结果不会从参数的位置反推类型参数，1.27 也一样。
- 所以"条件当参数"这个形状里，`2` 只能先推成 `int`，再在运行时交给 PG 转换，编译器不知道列的类型。想让字面量按列的类型转换，`T` 必须在写字面量之前就定下来：要么条件挂在生成方法返回的、带列类型的值上（链式），要么由生成的方法直接接收条件的值。
- 每个条件一个 `Where[T Integer](op, v T)`、返回不带类型参数的 `ListOption`：编译期能查"是整数"，`2` 也能直接写，但查不出 int64 变量给了 int32 列。

### 改动

（待用户定写法。下面是按 `...any` 写的计划。）

- `dbctx/clause.go`：删掉 `Integer`、`Clause[T]` 和它的方法。新增：
  - `ListOption`；
  - `Where(op string, v any, more ...any)`、`Desc`、`Limit(n)`；
  - 给生成代码用的 `OrderByQuery(opts, head, where, column, pk, args...) (query, args, limited)`：拼 SQL 的规则和 No.5 的 `Clause.Query` 一样。
  - `CheckNoPendingDelete` 不变。
- `dbctx/clause_test.go`：改成新写法；加上 `int`、命名整数类型、非整数值、奇数个参数、`Desc` / `Limit` 重复、nil 选项的用例。
- `gen/bean/template.go`：参数改成 `opts ...dbctx.ListOption`，先 `OrderByQuery` 再按 `limited` 调 `CheckNoPendingDelete`。
- `gen/bean/main.go`：`reservedNames` 的 `clause` 换成 `opts`，加 `limited`（新的局部变量）。查过本仓库、expservergo、expagent 的 pdb.xml 都没有这些列名。
- `gen/bean/main_test.go`、`dbpool/orderby_test.go`：跟着改写法。
- `ptable/` 重新生成；design.md、CLAUDE.md、README 的例子和说明跟着改。

### 用户否决

没改代码。看了 Go 1.27 的结论和 A / B / C 三组例子后，用户提出 `Select(ctx).WhereId(">", c1).AndId("<=", c5).OrderById().Desc().Limit(3)` 的链式写法（更新第六条），之后几轮定成 No.9。

## No.9 `Select` / `SelectBy…` 起头、按索引生成分阶段类型的链式查询 [已确认]

### 形状

```go
ptable.UserMailTable.Select(ctx).WhereId(">", c1).AndId("<=", c5).OrderById().Desc().Limit(3).List()
ptable.UserMailTable.SelectByUid(ctx, uid).WhereConfId(">", 2).OrderByConfId().Limit(20).List()
ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().Desc().First()
ptable.UserTable.Select(ctx).WhereId(">", lastID).OrderById().Limit(1000).List()
```

几轮定下来的（更新第六到第十条）：

- 结尾 `List()` 返回 `[]*T`，`First()` 自己加 `LIMIT 1`、返回 `*T` 或 nil（第七条）。用户想去掉它们（第九条），给的替代 `OrderById(dbctx.Desc, dbctx.Limit(3))` 不接受，沿用 `List` / `First`，复杂的查询照旧手写 SQL（第十条）。
- 唯一索引的等值查询用 `GetByXxx`，不进 `Select`（第八、九条）。
- 尽量在编译期报错（第十条）：等值条件挪进入口 `SelectBy<列>(ctx, …)`，和 `GetByXxx` / `ListByXxx` 同一种叫法。

### 规则

- 每个普通索引 (c0, …, cn-1)（主键算 (id)），对每个 k < n：入口 `Select`（k=0）或 `SelectBy<c0…ck-1>`，它的下一列是 ck。同一个入口可以有多个下一列（几个索引前缀相同时）。k = n（整个索引都是等值）不生成：唯一索引用 `GetBy…`，非唯一用 `ListBy…`。部分索引不生成。列的类型不限。
- 入口上有 `Where<ck>(op, v)` 和 `OrderBy<ck>()`；`Where<ck>` 返回的类型只有 `And<ck>(op, v)` 和 `OrderBy<ck>()`；`And<ck>` 返回的类型只有 `OrderBy<ck>()`。`v` 的类型是列的类型。
- `OrderBy…` 返回 `dbctx.Ordered[*T]`：`Desc()`、`Limit(n)`、`List()`、`First()`；`Desc()` 之后没有 `Desc`；`Limit(n)` 之后只有 `List()`。
- 编译期查不出来、运行时 panic 的只有：运算符不是 `>`、`>=`、`<`、`<=`；`Where` 和 `And` 在同一边；`Limit(n ≤ 0)`。
- SQL：`SELECT … WHERE <等值列 = $1…> [AND 列 op $k]… ORDER BY 列 [DESC], id [DESC] [LIMIT $n]`，排序列是主键时不补 id。`CheckPredicate` 查等值列和排序列（不含主键）；带 `Limit` 或 `First` 时 `CheckNoPendingDelete`。
- 中间类型导出（`MailSelectByUid` 这样）。原打算不导出，写测试时发现不导出就写不出返回半条链的函数（Go 的返回值不协变，接口也替不了），改成导出。入口方法名重复（比如索引 (uid, x) 的 `SelectByUidX` 和列 `uidX` 的索引）生成时报错。

### 改动

- `dbctx/clause.go` → `dbctx/select.go`：删 `Integer`、`Clause[T]`；新增 `SelectTable[R]`（表名、库名、`SELECT … FROM`、主键列、scan）、`Select[R]`（`NewSelect`、`Where`、`And`、`OrderBy`）、`Ordered[R]` / `Descending[R]` / `Limited[R]`（`List`、`First`）；拼 SQL 的规则同 No.5。`CheckNoPendingDelete` 不变。
- `gen/bean`：删 `orderByMethod`、`newOrderBy`、`orderByTypes`；新增按索引前缀算入口和下一列（`selectEntry`），模板生成入口方法和中间类型。`reservedNames` 去掉 `clause`、`args`（不再用）。
- 测试：`dbctx/select_test.go`（SQL、误用 panic）；`TestGenerateTableSelect`；编译期误用的测试（编一个故意写错的包，核对编译器报的错）；`dbpool/orderby_test.go` 改成 `select_test.go`。
- 文档：design.md、CLAUDE.md、README 跟着改。

实际做的：

- `dbctx/select.go`（新，替掉 `clause.go`）：`SelectTable[R]`、`Select[R]`（`NewSelect`、`Where`、`And`、`OrderBy`）、`Ordered[R]` / `Descending[R]` / `Limited[R]`；`query(limit)` 拼 SQL，`run` 先 `ReaderFromCtx`、`CheckPredicate`（有列时）、带 LIMIT 时 `CheckNoPendingDelete`，再 `QueryList`。值类型，等值参数在拼 SQL 时 `slices.Clone`，同一个前缀分出的几条查询互不影响。
- `dbctx/select_test.go`（新，替掉 `clause_test.go`）：9 种范围组合 × DESC × LIMIT；没有等值条件、按主键排；分支；误用 panic（`=`、`<>`、`gt`、空串，同一边两次，`Limit(0)` / `Limit(-1)`）；`CheckNoPendingDelete`。
- `gen/bean/main.go`：删 `orderByMethod`、`orderByTypes`、`newOrderBy`；新增 `selectEntry`、`selectColumn`、`addSelectEntries`（每个前缀一个入口，同名不同列报错）、`dirtyBit`。`reservedNames` 去掉 `clause`、`args`。
- `gen/bean/template.go`：每张表一个 `selectTable<类型>`；每个入口一个方法和类型，每个下一列三个类型（入口、`…Where<列>`、`…And<列>`）上的 `Where` / `And` / `OrderBy`。
- `gen/bean/main_test.go`：`TestGenerateTableSelect`（入口、下一列、不该有的方法）；`TestGenerateTableGuardsPredicateColumns` 改回 1 处；`TestGenerateTablePartialIndex` 原来断言没有 `) Select`（旧的 SelectXxx 查询），改成查具体的名字；拒绝用例换成入口方法名重复（索引 (uid, x, y) 和 (uidX, z)：(uid, x, y) 和 (uidX, y) 会先撞上 ListBy 的名字）。
- `ptable/select_misuse_test.go` + `ptable/testdata/selectmisuse/misuse.go`（新）：编译 10 行故意写错的链，逐行核对编译错误、没有多余的错误。把其中一行改成能编过的写法，测试会失败（试过）。
- `dbpool/select_test.go`（由 `orderby_test.go` 改名）：真实 PG 上的范围、相同值的顺序、DESC、LIMIT、First（含查不到）、按主键；事务里改等值列 / 排序列后再查 panic，删了再 `Limit` / `First` panic；Query 里查出来的行只读。
- `ptable/` 重新生成；design.md（2.7 表格两行、第 4 节的方法表和规则、内部名字列表、变更记录）、CLAUDE.md、README 跟着改。

### 已确认

- `go vet ./...`、`PDBGEN_REQUIRE_DB=1 go test ./...`、`CGO_ENABLED=1 PDBGEN_REQUIRE_DB=1 go test -race ./...` 在本地 PG 18 直连通过（Dev/pdbgen，基于 `1e4ccbc`）。
- 编译期：10 种写错的链都报了预期的编译错误（列不在索引里、范围列上按别的列排、int64 给 int32 列、`Limit` 后 `First`、`Desc` 两次、少了 `OrderBy`、第三个条件、跳过等值前缀、唯一索引的等值入口、`And` 换了列）。
- SQL 和 No.5 相同（拼法照搬，9 种组合的单测逐字符一致），No.5 的 EXPLAIN 结论继续有效，没有重跑。
- 下游：expservergo `9c052d8` 的临时导出，`go.work` 指向 Dev/pdbgen，`go tool bean` 重新生成：相对原来的 ptable 只有新增（0 行删除，14 张表 24 个入口）。删掉 `ext_sync.go` 的 6 个函数，16 处调用改成 Select 链（`ListByUidSince` → `SelectByUid(ctx, uid).WhereSyncSeq(">", since).OrderBySyncSeq().Limit(limit+1).List()` 等），`go build`、`go vet ./app/...`、`go vet -tags integration`（partition、npclife）通过，npclife、gm、legacy 的单元测试通过。
- **没验证**：expservergo 的 integration 测试（要连 exp_v1）；经过 pgBouncer 的执行计划；expagent 还在用 GitHub 的 `1e4ccbc`，没换。

## No.6 都不动，继续手写，只补运行时检查 [未实施]

### 形状

pdb.xml 和生成器都不变，范围查询继续写在 `ext_*.go` 里（现在每个函数四五行）。只在 `dbctx` 里补两样东西：

- `CheckNoPendingDelete(ctx, table)`：给带 limit 的手写查询调。
- 在 CLAUDE.md 和 design.md 里写明手写范围查询的模板（`CheckPredicate` 要列 WHERE 和 ORDER BY 用到的列，带 limit 的要调 `CheckNoPendingDelete`）。

### 代价

- 调用方什么都不用改，API 不变。
- 写漏 `CheckPredicate` 的风险还在（design.md 里记过出现过一次），只能靠评审和约定。
- expagent 要手写两个 ext 方法。

### 改动

未实施：用户选了 No.5（更新第三条）。No.6 里的 `CheckNoPendingDelete` 已经随 No.5 加进 dbctx，手写查询也能调。

## No.7 查询声明写在 Go 代码里 [已否决]

思路：在 `ext_*.go` 里写 `//pdbgen:query ListByUidSince uid, syncSeq > since limit` 这样的指令，生成器读出来再生成方法。

否决理由：查询的小语法和 No.1 一样，只是从 XML 挪到了注释里，相当于 MyBatis 的 `@Select` 注解。用户反对的是"写一套查询声明"，不只是"写在 pdb.xml 里"。如果用户其实只在意放在哪个文件，这一条可以重新拿出来。

# 待定（实现前要定；实现时的决定写在每条后面）

1. **No.5 还是 No.6**：用户选了 No.5。推荐 No.5：pdb.xml 不动，生成的方法自带 `CheckPredicate` 和 limit 的检查，expagent 一行手写 SQL 都不用。代价是多出一批 `ListBy…OrderBy…` 方法，现有调用方要改名。
2. **limit 遇到待删除的行**：已新增 `CheckNoPendingDelete`，记进 design.md 2.3、2.7 和变更记录。
3. **现有 `ListByXxx` 要不要统一加 `ORDER BY id`**：加上就能消掉 `ListByUid` 这两个手写函数，但会给每个现有列表查询加一次排序，也是对外行为的变化。这次没动，以后单独决定。
4. **No.5 要不要也给主键和单列索引生成**：生成了。`ListOrderById` 是分批扫全表的安全写法。
