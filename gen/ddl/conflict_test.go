package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"pdbgen/readxml"
)

// claimSchema 是一张按 reqId 去重的领奖表，唯一索引叫 idx_req_id：它没建上，同一个请求就能领两次。
func claimSchema(t *testing.T, schemaName string) *readxml.Schema {
	t.Helper()
	s, err := readxml.ParseSchema(strings.NewReader(`<pdb schema="`+schemaName+`">
  <bean name="Claim">
    <variable name="id" type="int64"/>
    <variable name="reqId" type="int64"/>
  </bean>
  <table name="reward_claim" bean="Claim" lock="none">
    <primaryKey variable="id" autoIncrement="true"/>
    <index variable="reqId" unique="true" name="idx_req_id"/>
  </table>
</pdb>`), "pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// claimTwice 插入两次同一个 req_id，报告第二次有没有被数据库拒绝。
func claimTwice(t *testing.T, conn *pgx.Conn, schemaName string) (rejected bool) {
	t.Helper()
	insert := `INSERT INTO "` + schemaName + `".reward_claim (req_id) VALUES (42)`
	mustExec(t, conn, insert)
	_, err := conn.Exec(t.Context(), insert)
	return err != nil && strings.Contains(err.Error(), "23505")
}

// TestNameTakenByAnotherObject 表、主键、索引的名字已经被 schema 里别的东西占着：生成时就报错，说清是被谁占的。
// 占名字的东西不动。
func TestNameTakenByAnotherObject(t *testing.T) {
	for _, tc := range []struct{ name, sql, want string }{
		{"别的表的索引", `CREATE TABLE %[1]s.legacy (id bigint); CREATE INDEX idx_req_id ON %[1]s.legacy (id)`, `pdb.xml:8: table reward_claim: the name idx_req_id is already used by an index on table legacy`},
		{"别的表的唯一索引", `CREATE TABLE %[1]s.legacy (id bigint); CREATE UNIQUE INDEX idx_req_id ON %[1]s.legacy (id)`, "the name idx_req_id is already used by an index on table legacy"},
		{"表", `CREATE TABLE %[1]s.idx_req_id (id bigint)`, "the name idx_req_id is already used by a table"},
		{"序列", `CREATE SEQUENCE %[1]s.idx_req_id`, "the name idx_req_id is already used by a sequence"},
		{"视图", `CREATE VIEW %[1]s.idx_req_id AS SELECT 1 AS id`, "the name idx_req_id is already used by a view"},
		{"主键名", `CREATE TABLE %[1]s.legacy (id bigint); CREATE INDEX pk_reward_claim_id ON %[1]s.legacy (id)`, "pdb.xml:7: table reward_claim: the name pk_reward_claim_id is already used by an index on table legacy"},
		{"表名是视图", `CREATE VIEW %[1]s.reward_claim AS SELECT 1 AS id`, "pdb.xml:6: table reward_claim: the name reward_claim is already used by a view"},
		{"表名是别的表的分区", `CREATE TABLE %[1]s.legacy (id bigint) PARTITION BY RANGE (id); CREATE TABLE %[1]s.reward_claim PARTITION OF %[1]s.legacy DEFAULT`, "the name reward_claim is already used by a partition"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, name := tempSchema(t)
			mustExec(t, conn, fmt.Sprintf(tc.sql, `"`+name+`"`))
			ddl, err := generate(t.Context(), claimSchema(t, name), conn)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("期望 %q，实际 %v", tc.want, err)
			}
			if err != nil {
				return
			}
			if _, err := conn.Exec(t.Context(), ddl); err != nil {
				t.Logf("执行时报错: %v", err)
				mustExec(t, conn, "ROLLBACK")
			} else if !claimTwice(t, conn, name) {
				t.Error("执行成功，但唯一约束没有生效：同一个 req_id 插入了两次")
			}
		})
	}
}

// TestNameTakenAfterGenerate 生成之后、执行之前，名字被别的索引或者同名的表占了：执行失败，整个事务回滚，
// 不能"成功"却少建一个唯一索引。没有冲突时唯一约束真的生效；同一份 DDL 执行第二次也是失败，不会悄悄跳过。
func TestNameTakenAfterGenerate(t *testing.T) {
	for _, tc := range []struct{ name, sql string }{
		{"索引", `CREATE TABLE %[1]s.legacy (id bigint); CREATE INDEX idx_req_id ON %[1]s.legacy (id)`},
		{"表", `CREATE TABLE %[1]s.reward_claim (id bigint)`},
	} {
		conn, name := tempSchema(t)
		ddl, err := generate(t.Context(), claimSchema(t, name), conn)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, conn, fmt.Sprintf(tc.sql, `"`+name+`"`))
		if _, err := conn.Exec(t.Context(), ddl); err == nil || !strings.Contains(err.Error(), "42P07") {
			t.Errorf("%s: 名字被占了，执行应该失败（42P07），实际 %v", tc.name, err)
		}
		mustExec(t, conn, "ROLLBACK")
	}

	conn, name := tempSchema(t)
	s := claimSchema(t, name)
	ddl, err := generate(t.Context(), s, conn)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, ddl)
	if !claimTwice(t, conn, name) {
		t.Error("同一个 req_id 第二次插入应该撞唯一索引")
	}
	if again, err := generate(t.Context(), s, conn); err != nil || strings.Contains(again, "CREATE UNIQUE") || strings.Contains(again, "CREATE TABLE") {
		t.Errorf("再生成一次应该无事可做: %v\n%s", err, again)
	}
	if _, err := conn.Exec(t.Context(), ddl); err == nil {
		t.Error("同一份 DDL 执行第二次应该失败")
	}
	mustExec(t, conn, "ROLLBACK")
}

// TestNameTakenInBase -base 不连库，同样查名字：旧版本里的索引挪给了新表。
func TestNameTakenInBase(t *testing.T) {
	old := claimSchema(t, "game")
	old.Tables[0].Name = "old_claim"
	existing, err := databaseFromSchema(old, "game")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := generateFrom(claimSchema(t, "game"), existing); err == nil || !strings.Contains(err.Error(), "the name idx_req_id is already used by an index on table old_claim") {
		t.Errorf("应该报名字被占，实际 %v", err)
	}
}

// predicateSchema 的部分唯一索引：paid 而且 where 成立的行里 req_id 唯一。
func predicateSchema(t *testing.T, schemaName, where string) *readxml.Schema {
	t.Helper()
	s, err := readxml.ParseSchema(strings.NewReader(`<pdb schema="`+schemaName+`">
  <bean name="Claim">
    <variable name="id" type="int64"/>
    <variable name="reqId" type="int64"/>
    <variable name="a" type="bool"/>
    <variable name="b" type="bool"/>
    <variable name="order" type="int32"/>
    <variable name="kind" type="int16"/>
    <variable name="big" type="int64"/>
  </bean>
  <table name="reward_claim" bean="Claim" lock="none">
    <primaryKey variable="id" autoIncrement="true"/>
    <index variable="reqId" unique="true" where="`+where+`" method="Claimed" name="idx_req_id"/>
  </table>
</pdb>`), "pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestPredicateRoundTrip genddl 自己建的部分索引，再生成一次认得出来（每种类型、正负、大数、关键字列名）；
// -base 推出来的条件和库里读出来的逐字一样。
func TestPredicateRoundTrip(t *testing.T) {
	for _, where := range []string{
		"a=true", "a=false", "a=false, b=true", "a=true, b=false, order=0",
		"order=0", "order=7", "order=-1", "order=2147483647", "order=-2147483648", "kind=3", "kind=-3", "kind=-32768",
		"big=1", "big=-1", "big=2147483647", "big=2147483648", "big=-2147483648", "big=-2147483649", "big=-9223372036854775808",
		"big=5000000000, a=false, kind=-1",
	} {
		conn, name := tempSchema(t)
		s := predicateSchema(t, name, where)
		ddl, err := generate(t.Context(), s, conn)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, conn, ddl)
		if ddl, err = generate(t.Context(), s, conn); err != nil || strings.Contains(ddl, "INDEX") {
			t.Errorf("%s: 再生成一次应该无事可做: %v\n%s", where, err, ddl)
		}
	}
}

// TestPredicateMismatch 库里的条件和 pdb.xml 的意思不同时报错，不重建。意思相同、写法不同的只认得 PostgreSQL 自己会化成一样的
// （空格、多余的括号），其余宁可报错让人看一眼。
func TestPredicateMismatch(t *testing.T) {
	const same, differs = true, false
	for _, tc := range []struct {
		where, sql string
		ok         bool
	}{
		{"a=false, b=true", `NOT a AND b`, same},
		{"a=false, b=true", `( ( NOT  a ) AND ( ( b ) ) )`, same},
		{"a=false, b=true", `NOT "a" AND "b"`, same},
		{"order=-1", `"order" = -1`, same},
		{"order=-1", `"order" = '-1'::integer`, same},
		{"a=true", `a AND TRUE`, differs},
		{"a=false, b=true", `NOT (a AND b)`, differs}, // 去掉括号就和上面一样
		{"a=false, b=true", `NOT (a OR b)`, differs},
		{"a=false, b=false", `NOT (a AND NOT b)`, differs},
		{"a=true, b=true", `a OR b`, differs},
		{"a=true, b=true", `a AND b IS NOT NULL`, differs},
		{"a=true", `a IS TRUE`, differs},
		{"a=true", `a IS NOT FALSE`, differs},
		{"order=0", `"order" = 1`, differs},
		{"order=0", `"order" = 0 OR a`, differs},
		{"order=0", `"order"::text = '(0)'`, differs},
		{"order=0", `"Order" = 0`, differs},
		{"big=1", `big::integer = 1`, differs},
	} {
		conn, name := tempSchema(t)
		s := predicateSchema(t, name, tc.where)
		ddl, err := generate(t.Context(), s, conn)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, conn, ddl)
		mustExec(t, conn, `ALTER TABLE "`+name+`".reward_claim ADD COLUMN "Order" integer NOT NULL DEFAULT 0; DROP INDEX "`+name+`".idx_req_id; `+
			`CREATE UNIQUE INDEX idx_req_id ON "`+name+`".reward_claim (req_id) WHERE `+tc.sql)
		_, err = generate(t.Context(), s, conn)
		if tc.ok && err != nil || !tc.ok && (err == nil || !strings.Contains(err.Error(), "index idx_req_id definition mismatch")) {
			t.Errorf("pdb.xml 是 %s，库里是 WHERE %s：期望通过=%v，实际 %v", tc.where, tc.sql, tc.ok, err)
		}
	}

	// 意思确实不同：NOT (a AND b) 管着 a=false、b=false 的行，NOT a AND b 不管
	conn, name := tempSchema(t)
	ddl, err := generate(t.Context(), predicateSchema(t, name, "a=false, b=true"), conn)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, ddl)
	insert := `INSERT INTO "` + name + `".reward_claim (req_id, a, b) VALUES (1, false, %v)`
	mustExec(t, conn, fmt.Sprintf(insert, false))
	mustExec(t, conn, fmt.Sprintf(insert, false))
	mustExec(t, conn, fmt.Sprintf(insert, true))
	if _, err := conn.Exec(t.Context(), fmt.Sprintf(insert, true)); err == nil {
		t.Error("NOT a AND b 的行里 req_id 应该唯一")
	}
}

// TestRenameWarning 库里有 pdb.xml 没有的列、又要加列时，提醒可能是改名：照着加列，数据就留在旧列里了。
func TestRenameWarning(t *testing.T) {
	existing, err := databaseFromSchema(claimSchema(t, "game"), "game")
	if err != nil {
		t.Fatal(err)
	}
	const warning = `-- WARNING: the database has columns that are not in pdb.xml: "req_id".`

	s := claimSchema(t, "game")
	s.Tables[0].Indexes = nil
	s.Beans[0].Variables[1].Name = "requestId"
	if ddl, err := generateFrom(s, existing); err != nil || !strings.Contains(ddl, warning) || !strings.Contains(ddl, `ADD COLUMN "request_id"`) {
		t.Errorf("改了列名应该提醒: %v\n%s", err, ddl)
	}

	s = claimSchema(t, "game")
	s.Beans[0].Variables = append(s.Beans[0].Variables, readxml.Variable{Name: "requestId", Type: "int64"})
	if ddl, err := generateFrom(s, existing); err != nil || strings.Contains(ddl, "WARNING") {
		t.Errorf("只加列不用提醒: %v\n%s", err, ddl)
	}
}
