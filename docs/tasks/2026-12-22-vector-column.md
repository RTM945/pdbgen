# 调查：向量列

状态：已完成（未提交）
开始：2026-12-22　分支：feat/orderby-query

# 问题

> 是否要支持分区表，如果支持pdb.xml会改成什么样，是否要支持向量查询，如果支持会变成什么样

> 继续做向量的支持

# 验证 [已确认]

- 新测试：pdb.xml 里的 `vector(N)` 能建表、插入、修改、回滚，查询不带这一列；手写的最近邻查询查得对。
- genddl：建表语句带 `vector(N)`；再跑一遍无事可做；维数对不上报错；给已有的表加向量列报错。
- 现有的表生成的代码一个字节都不变。
- 日志里不出现整条向量。
- 要 pgvector：`pdb.xml` 指的 `gamedb` 没装，`app` 不是超级用户装不了。那是几个项目共用的库，不动它；用同一个镜像（`pgvector/pgvector:0.8.7-pg18-trixie`）另起临时容器，把测试程序放进去跑，跑完删掉。

# 方案

- No.1 只支持列类型，只写不读，最近邻查询手写 [已确认]

## No.1 只支持列类型，只写不读，最近邻查询手写

依据是 expservergo 的 `user_memory`（`logic/memory/pg.go`）：向量只写进去、在 SQL 里比较，从来不读回来；两个最近邻查询里一个的条件是动态拼的，生成不了固定的形状。

- `<variable name="embedding" type="vector(1024)"/>`，1 到 16000 维（pgvector 的上限）。
- 生成 `SetEmbedding(v []float32)`，没有 getter；`SELECT` 的列和 scan 都不带它（1024 维约 4 KB）。
- 内存里存 pgvector 的文本写法（`dbctx.Vector`，底层是 string），不存 `[]float32`：能直接用 `!=` 比较，快照的浅拷贝就够，也不和调用方共用切片；发 SQL 本来就要转成文本。
- 维数不对时 setter panic；没给值就 `Insert` 时 panic（列是 NOT NULL，没有合理的默认值）。
- 不能进主键和索引；分区表里不支持（没有用到的地方）。
- 手写查询的参数用 `dbctx.NewVector(vec)`。
- genddl：只能随建表一起建，给已有的表加时报错，因为没有默认值；不管 `CREATE EXTENSION vector`（要超级用户，部署时执行）。
- 不支持 HNSW / IVFFlat 索引：按 uid 过滤时近似查询会查不全，下游实测一个人 1000 条精确算只要 1.7 ms。
- SQL 日志里只写前几个数和维数。

### 改动

- `dbctx/vector.go`；`readxml.VectorDims`；`gen/bean`（`field.Dims`、`tableGen.ReadFields`、setter 和 Insert 模板）；`gen/ddl`（`sqlType`、没有默认值的列、从 `atttypmod` 读维数）；`dbpool/logger.go` 截短。
- 测试表 `dbpool/testdata/vector/`，手写的 `Nearest` 是给使用者的例子。

### 已确认

临时容器里 `TestVectorColumn`（`-race`）、`TestVectorAgainstDatabase` 通过；其余 `dbpool` 测试在容器里也通过，只有 `TestPartitionMisuseDoesNotCompile` 因为容器里没有 Go 跑不了，它在本机通过。本机（`gamedb`，没装 pgvector）全量通过，跳过向量的连库测试。`ptable` 和分区测试表重新生成后没有变化。临时容器已删。

之后又在本地 PG 装了 pgvector 的 `memtest` 库上跑过向量测试（`dbpool` 带 `-race`），并临时写了一个 1024 维的测试：200 条随机向量存取逐位相同，20 次最近邻查询的前 10 条和 Go 里精确算的一致。测试 schema 已删。

跑全量时碰到 `TestSQLErrorIsReturned` 偶发失败（80 次里 5 次）：它的预算只有 50 ms，这台机器到 PG 的一次往返有时就超过，`BEGIN` 自己超时，错误里没有查询语句。预算改成 500 ms 后 80 次全过。和向量无关，框架没有问题。

没验证：别的 pgvector 版本、经过 pgBouncer。
