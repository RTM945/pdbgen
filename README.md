# pdbgen

面向游戏服务端的 PostgreSQL 数据访问框架：`pdb.xml` 定义表结构，生成器产出建表 / 迁移 SQL 和带脏标记的 Go 代码，运行时在一个事务里把修改合并成一次往返落库。

- 一次请求一个事务，事务开头拿玩家的 uid 咨询锁，同一个玩家的请求一个接一个执行；
- 业务只调 `SetXxx`，提交前只把改过的列合并成一个 Batch 发出；
- 同一个事务里同一行只有一个对象，失败时内存里的对象恢复成从库里读到的样子；
- `AfterCommit` / `AfterRollback` 在结果确定之后执行，发包不会早于提交（不保证送达，见 design.md 3.2）；
- 事务固定是 READ COMMITTED，不受数据库默认隔离级别影响：等到咨询锁之后读到的一定是前一个持有者提交的数据；
- 往返少：BEGIN 和加锁一次发出，持锁改一行一共 4 次往返；一次查一组、插一组各只花一次（`ListByIds`、`InsertAll`）；
- 用错了当场失败：事务外改实体、改按值拷贝出来的实体、改已经删除的实体、不持锁改别的玩家的行、嵌套事务、`pdb.xml` 写错的属性。

```go
schema, err := readxml.LoadSchema("pdb.xml")
if err != nil {
    return err
}
if err := dbpool.Init(ctx, schema); err != nil { // 或者 dbpool.Open(ctx, dbpool.Config{...})
    return err
}
defer dbpool.Close() // 排在服务优雅关闭之后

// 玩家请求：拿 uid 的 try 锁，上一个请求还没结束就立即返回 ErrAdvisoryLockNotAcquired
err = dbpool.Procedure(ctx, dbpool.ProcedureOptions{Lock: dbpool.TryAdvisoryLock(uid)}, func(ctx context.Context) error {
    e := ptable.UserRedEnvelopeTable.GetByUidActId(ctx, uid, actID)
    if e == nil {
        e = ptable.NewRedEnvelope()
        e.SetUid(uid)
        e.SetActId(actID)
        ptable.UserRedEnvelopeTable.Insert(ctx, e)
    }
    if e.TodayCount() >= dailyLimit {
        return ErrDailyLimit // 返回 error 或 panic 都会回滚，什么都不会改
    }
    e.SetTodayCount(e.TodayCount() + 1) // 提交前只 UPDATE 这一列
    dbctx.AfterCommit(ctx, func(context.Context) { session.Send(reply) })
    return nil
})
// err 是 nil、业务自己的错误、SQL 错误（唯一键冲突用 errors.As 取 *pgconn.PgError）、
// dbpool.ErrAdvisoryLockNotAcquired（玩家忙）、dbpool.ErrTimeout、dbpool.ErrRowChanged 或 dbpool.ErrCommitUnknown

// 循环里逐个查、逐条插，每次都是一次网络往返。一次查一组、插一组只花一次：
err = dbpool.Procedure(ctx, dbpool.ProcedureOptions{Lock: dbpool.AdvisoryLock(uid)}, func(ctx context.Context) error {
    old := ptable.UserMailTable.ListByUidConfIds(ctx, uid, confIDs) // pdb.xml 的索引写 batch="true" 才有；按主键的 ListByIds 都有
    for _, m := range old {
        m.SetState(read)
    }
    ptable.UserMailTable.InsertAll(ctx, newMails) // 主键都回填，之后照常 SetXxx / Delete
    return nil
})

// 事务外的只读查询
err = dbpool.Query(ctx, func(ctx context.Context) error {
    mails = ptable.UserMailTable.ListByUidConfId(ctx, uid, confID) // 同一个方法，事务里、Query 里都能调
    // 索引上的范围、排序和 LIMIT：WHERE uid = $1 AND conf_id > $2 ORDER BY conf_id, id LIMIT $3
    mails = ptable.UserMailTable.SelectByUid(ctx, uid).WhereConfId(">", confID).OrderByConfId().Limit(20).List()
    last := ptable.UserMailTable.SelectByUid(ctx, uid).OrderByConfId().Desc().First() // 查不到 nil
    return nil
})

// 再连一个库：另一个 pdb.xml（写不同的 name、生成到另一个包），用 dbpool.New 开句柄，方法和包级函数同名。
// 在这个句柄的事务里碰默认库的表（反过来也一样）当场 panic，不会把 SQL 发到错的库上
logDB, err := dbpool.New(ctx, dbpool.SchemaConfig(logSchema))
err = logDB.WithTx(ctx, func(ctx context.Context) error {
    logtable.ModelCallTable.Insert(ctx, call)
    return nil
})
```

更完整的业务写法见 [internal/example/logic/redenvelope](internal/example/logic/redenvelope/red_envelope.go)；充值、购买这类重试不能重复生效的请求，见 [internal/example/purchase](internal/example/purchase/purchase.go)。

## pdb.xml

```xml
<?xml version="1.0" encoding="UTF-8"?>
<pdb url="postgres://app:app@127.0.0.1:5432/gamedb?sslmode=disable"
     genOutput="./ptable" schema="public"
     poolMaxConns="100" statementTimeout="5s" lockTimeout="1s" transactionTimeout="5s"
     showSQL="true" slowSQL="200ms" appName="lobby-svc">

    <bean name="RedEnvelope">
        <variable name="id" type="int64"/> 自增主键
        <variable name="uid" type="int64"/> 玩家
        <variable name="actId" type="int32"/> 活动
        <variable name="todayCount" type="int32"/> 今天领了几次
    </bean>

    <!-- lock="uid"：每一行归 uid 那把咨询锁管，不持有它的事务只能读。必须写明，不归哪把锁管的表写 lock="none" -->
    <table name="user_red_envelope" bean="RedEnvelope" lock="uid">
        <primaryKey variable="id" autoIncrement="true"/>
        <index variable="uid,actId" unique="true"/> 生成 GetByUidActId；加上 batch="true" 另有 ListByUidActIds(ctx, uid, actIds)
    </table>
</pdb>
```

聊天记录、日志这类只增不改的表可以按时间分区，分区列存 unix 秒：

```xml
<table name="chat_message" bean="ChatMessage">
    <primaryKey variable="uid,npcId,seq,createdAt"/> 必须包含分区列
    <partition variable="createdAt" interval="720h"/> 每 30 天一个分区（不是自然月），只能是 24h 的整数倍
</table>
```

```go
ptable.ChatMessageTable.CreatePartitions(ctx, now, now.AddDate(0, 3, 0)) // 在事务里调；启动时和每天一次，没有分区就插不进去
ptable.ChatMessageTable.SelectByUidNpcId(ctx, uid, npcID).CreatedAtBetween(from, to).OrderBySeq().List() // 范围必填
```

`showSQL` 会把参数（玩家的数据）写进日志，只在开发时打开；线上只配 `slowSQL`，记慢的、失败的语句，不带参数；慢的事务另记一条，带着和数据库交互了几次。

时长都是 Go 的 [time.ParseDuration](https://pkg.go.dev/time#ParseDuration) 写法（`200ms`、`1.5s`、`1m30s`、`1h`），必须带单位，不支持 `d`、`w`；不写或者写 `0` 用默认值。以前的 `*Ms` 属性和 `days` 已经去掉，怎么迁移见 [docs/design.md](docs/design.md) 变更记录 2026-12-24。

属性写错、元素写错都会报错并指出行号。全部属性和生成规则见 [docs/design.md](docs/design.md) 第 4 节。

### 向量列

`<variable name="embedding" type="vector(1024)"/>`，要先在库里装 pgvector（超级用户执行 `CREATE EXTENSION vector`）。这一列只写不读，最近邻查询自己写，放在 `ptable/ext_*.go` 里：

```go
m.SetEmbedding(vec) // []float32，维数不对会 panic；Insert 之前必须给值

const query = "SELECT " + selectColumnsUserMemory + ` FROM "public"."user_memory" WHERE "uid" = $1 ORDER BY "embedding" <=> $2 LIMIT $3`
return dbctx.QueryList(ctx, dbctx.ReaderFromCtx(ctx, DBName), query, scanUserMemory, uid, dbctx.NewVector(vec), n)
```

规则见 [docs/design.md](docs/design.md) 4.2。

## 生成

```bash
go run ./gen/bean -schema ./internal/example/pdb.xml           # 生成 ptable/<表名>.pdb.go，删掉不再需要的生成文件
go run ./gen/ddl -schema ./internal/example/pdb.xml > ddl.sql  # 对照库里的结构生成增量 DDL（包在一个事务里），检查后手工执行
go run ./gen/ddl -schema new.xml -base old.xml > ddl.sql   # 不连库：old.xml 建出来的库升到 new.xml 的增量（old.xml 也要是现在的写法）
go run ./gen/ddl -schema ./internal/example/pdb.xml -base empty > ddl.sql   # 不连库：完整的建表语句
```

用 `psql -v ON_ERROR_STOP=1 -f ddl.sql` 执行，不加这个参数时失败了退出码也是 0。对线上的库执行前先 `SET lock_timeout = '3s';`，大表的索引改成 `CREATE INDEX CONCURRENTLY` 单独建，见 [docs/design.md](docs/design.md) 第 4 节。

在用 pdbgen 的项目里，把两个生成器登记成工具，版本跟着 go.mod 走：

```bash
go get -tool pdbgen/gen/bean pdbgen/gen/ddl
go tool bean -schema app/test/pdb.xml
go tool ddl -schema app/test/pdb.xml > ddl.sql
```

## 本地 PostgreSQL

直连，不经过 pgBouncer。镜像带 pgvector，不用向量列的话普通的 `postgres:18` 也行。

```bash
docker run --name my-postgres -p 127.0.0.1:5432:5432 -e POSTGRES_PASSWORD=mysecretpassword -d pgvector/pgvector:0.8.7-pg18-trixie
docker exec my-postgres psql -U postgres -c "CREATE USER app WITH PASSWORD 'app';"
docker exec my-postgres psql -U postgres -c "CREATE DATABASE gamedb OWNER app;"
# dbpool.Query 没有事务，SET LOCAL 管不到它，服务端的语句超时用角色级设置
docker exec my-postgres psql -U postgres -c "ALTER ROLE app SET statement_timeout = '5s';"
# 向量列要的扩展，只有超级用户能装；没装时向量的集成测试会跳过
docker exec my-postgres psql -U postgres -d gamedb -c "CREATE EXTENSION IF NOT EXISTS vector;"
```

用 app 登录建表，表的所有者是 app，应用就不会报权限问题：

```bash
docker exec -it my-postgres psql -U app -d gamedb
```

要经过 pgBouncer 时，怎么起、第三方 SQL 工具登录要的 SQL、框架这边要注意什么，见 [docs/pgbouncer.md](docs/pgbouncer.md)。

`go test ./...` 连上面这套库跑集成测试，连不上时跳过；`PDBGEN_REQUIRE_DB=1 go test -count=1 ./...` 连不上直接失败，并且不用上次缓存的结果，正式验收用它。

语义、技术选型、生成器规则、已知缺口和变更记录见 [docs/design.md](docs/design.md)；怎么改这个仓库见 [CLAUDE.md](CLAUDE.md)。
