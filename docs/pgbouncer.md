# 经过 pgBouncer 连接

默认是直连 PostgreSQL，不需要 pgBouncer。实例多到连接数不够时才考虑它：服务自己的连接池（pgxpool）已经是长连接复用。

## 框架这边

代码和 pgBouncer 的 **transaction 模式**兼容，不需要开关：

- 不缓存 prepared statement（`QueryExecModeExec`），genddl 连库也一样。
- 超时用 `SET LOCAL`，咨询锁用事务级的（`pg_advisory_xact_lock`），都随事务结束。

要改的只有部署：

- `pdb.xml` 的 `url` 指到 pgBouncer 的端口（下面是 6432）。
- `MAX_CLIENT_CONN` 要大于实例数 × `poolMaxConns`。下面例子里的 100 只适合本地跑一个服务。
- `dbpool.Query` 的服务端超时照旧用角色级设置（`ALTER ROLE app SET statement_timeout`），不要写进连接参数，pgBouncer 会拒绝。
- 手写的 SQL 不能用连接级的东西：不带 `LOCAL` 的 `SET`、会话级咨询锁、`LISTEN`。

2026-09-23 到 12-10 本地经过 pgBouncer（PG 14），之后改成直连。**之后加的功能（Select 链、分区表、向量列、慢 SQL 日志）没有经过 pgBouncer 测过**，启用前先把 `url` 指过去跑一遍 `PDBGEN_REQUIRE_DB=1 go test ./...`。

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
