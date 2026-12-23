# 经过 pgBouncer 连接

默认是直连 PostgreSQL，不需要 pgBouncer。实例多到连接数不够时才考虑它：服务自己的连接池（pgxpool）已经是长连接复用。

## 框架这边

代码和 pgBouncer 的 **transaction 模式**兼容，不需要开关：

- 不缓存 prepared statement（`QueryExecModeExec`），genddl 连库也一样。
- 超时用 `SET LOCAL`，隔离级别写在 BEGIN 里，咨询锁用事务级的（`pg_advisory_xact_lock`），都随事务结束。

要改的只有部署：

- `pdb.xml` 的 `url` 指到 pgBouncer 的端口（下面是 6432）。
- `MAX_CLIENT_CONN` 要大于实例数 × `poolMaxConns`。下面例子里的 100 只适合本地跑一个服务。
- `dbpool.Query` 的服务端超时照旧用角色级设置（`ALTER ROLE app SET statement_timeout`），不要写进连接参数，pgBouncer 会拒绝。
- 手写的 SQL 不能用连接级的东西：不带 `LOCAL` 的 `SET`、会话级咨询锁、`LISTEN`。

## 两层连接

- pgxpool 管的是**服务到 pgBouncer** 的连接，`Stats.Pool`、`poolMaxConns` 说的都是它。
- **pgBouncer 到 PostgreSQL** 的连接由 pgBouncer 分配。transaction 模式下，同一条客户端连接上的两个事务可能落在不同的后端上。

所以 `pg_backend_pid()` 变了不代表 pgxpool 换了连接，没变也不代表没换。要知道 pgxpool 有没有丢连接，看 `Stat().NewConnsCount()`（`TestBeginFailures`）。

## 验证

用一次性的数据库，把 `url` 指到 pgBouncer，跑 `PDBGEN_REQUIRE_DB=1 go test -count=1 ./...`，再加 `-race` 跑一遍。

`TestIsolationLevel`、`TestLockWaitReadsCommitted` 用连接参数改默认隔离级别，pgBouncer 会拒绝这个参数，所以经过它时跳过（6 个子测试）。要验证同一件事，就改那个一次性数据库的角色默认值，重启 pgBouncer，临时去掉 `openIsolation` 里的连接参数、`isolationLevels` 只留这一个，再跑全部测试：

```sql
ALTER ROLE app SET default_transaction_isolation = 'repeatable read';
```

2026-12-23，PostgreSQL 16.2 + PgBouncer 1.24.1（transaction 模式，`default_pool_size=20`），加上往返优化之后的版本：412 项通过，`TestBeginFailures` 有 3 项失败（含父测试），1 项因为 PG 版本跳过。失败的原因是测试用后端 PID 判断连接有没有留着，改成数 pgxpool 新建的连接后 415 项通过。

2026-12-23，第三轮审查修复之后，PostgreSQL 18.7 + PgBouncer 1.24.1（同样的配置）：

| 情况 | 通过 | 失败 | 跳过 |
|---|---|---|---|
| 全部测试 | 431 | 0 | 6（上面说的隔离级别子测试） |
| 全部测试加 `-race`，没有竞态 | 431 | 0 | 6 |
| 角色默认是 `repeatable read`，按上面的办法改过测试 | 433 | 0 | 0 |

## 本地起一个

先按 [README](../README.md) 起好 `my-postgres`，再放进同一个网络：

```bash
docker pull edoburu/pgbouncer
docker network create pgnet
docker network connect pgnet my-postgres
```

让第三方 SQL 工具也能经过 pgBouncer 登录：pgBouncer 用下面的函数查用户的密码（`AUTH_QUERY`）。读 `pg_shadow` 需要超级用户，所以用 postgres 登录 gamedb 执行：

```sql
CREATE SCHEMA IF NOT EXISTS pgbouncer;
CREATE OR REPLACE FUNCTION pgbouncer.get_auth(p_usename text)
RETURNS TABLE(usename name, passwd text) AS $$
  SELECT usename, passwd FROM pg_catalog.pg_shadow WHERE usename = p_usename;
$$ LANGUAGE sql SECURITY DEFINER;

GRANT USAGE ON SCHEMA pgbouncer TO app;
GRANT EXECUTE ON FUNCTION pgbouncer.get_auth(text) TO app;
```

```bash
docker run -d \
  --name my-pgbouncer \
  --network pgnet \
  -p 6432:6432 \
  -e DATABASE_URL="postgres://app:app@my-postgres:5432/gamedb" \
  -e LISTEN_PORT=6432 \
  -e AUTH_TYPE=scram-sha-256 \
  -e AUTH_USER=app \
  -e AUTH_QUERY="SELECT * FROM pgbouncer.get_auth(\$1)" \
  -e POOL_MODE=transaction \
  -e DEFAULT_POOL_SIZE=20 \
  -e MAX_CLIENT_CONN=100 \
  edoburu/pgbouncer:latest
```
