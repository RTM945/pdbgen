package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"pdbgen/readxml"
)

// partitionSchema 是一张 msg 表。partition 是 <partition> 那一行（空 = 普通表），extra 加在 bean 里。
func partitionSchema(t *testing.T, schemaName, partition, extra string) *readxml.Schema {
	t.Helper()
	s, err := readxml.ParseSchema(strings.NewReader(`<pdb schema="`+schemaName+`">
  <bean name="Msg">
    <variable name="uid" type="int64"/>
    <variable name="createdAt" type="int64"/>
    <variable name="end" type="int64"/>`+extra+`
  </bean>
  <table name="msg" bean="Msg">
    <primaryKey variable="uid,createdAt,end" name="pk_msg"/>
    `+partition+`
    <index variable="uid" where="end=0" method="Open"/>
    <index variable="end"/>
  </table>
</pdb>`), "pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const byCreatedAt = `<partition variable="createdAt" days="30"/>`

// TestGeneratePartitionedAgainstDatabase 分区表在真实 PG 上：建父表、挂上分区后再跑都无事可做（分区不当成表，
// 父表的索引读得到）、加列传到分区、分区方式对不上报错。
func TestGeneratePartitionedAgainstDatabase(t *testing.T) {
	base, err := readxml.LoadSchema("../../internal/example/pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	conn, err := connect(ctx, base.URL)
	if err != nil {
		if os.Getenv("PDBGEN_REQUIRE_DB") != "" {
			t.Fatalf("连不上 pdb.xml 里的数据库: %v", err)
		}
		t.Skipf("跳过集成测试，连不上 pdb.xml 里的数据库: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	name := fmt.Sprintf("pdbgen_ddl_part_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		if _, err := conn.Exec(context.Background(), `DROP SCHEMA IF EXISTS "`+name+`" CASCADE`); err != nil {
			t.Errorf("删除临时 schema %s 失败: %v", name, err)
		}
	})

	exec := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	gen := func(s *readxml.Schema) string {
		t.Helper()
		ddl, err := generate(ctx, s, conn)
		if err != nil {
			t.Fatal(err)
		}
		return ddl
	}
	upToDate := func(s *readxml.Schema) {
		t.Helper()
		ddl := gen(s)
		for _, stmt := range []string{"CREATE TABLE", "ALTER TABLE", "CREATE INDEX"} {
			if strings.Contains(ddl, stmt) {
				t.Fatalf("不应该再生成 %s:\n%s", stmt, ddl)
			}
		}
		got, err := inspectDatabase(ctx, conn, name)
		if err != nil {
			t.Fatal(err)
		}
		want, err := databaseFromSchema(s, name)
		if err != nil {
			t.Fatal(err)
		}
		if diff := diffTables(want, got); diff != "" {
			t.Fatalf("databaseFromSchema 和库里读出来的不一样：%s", diff)
		}
	}

	v1 := partitionSchema(t, name, byCreatedAt, "")
	ddl := gen(v1)
	if !strings.Contains(ddl, `) PARTITION BY RANGE ("created_at");`) || strings.Contains(ddl, "IDENTITY") {
		t.Fatalf("应该建按 created_at 分区、没有自增列的父表:\n%s", ddl)
	}
	exec(ddl)
	upToDate(v1)
	exec(`CREATE TABLE "` + name + `"."msg_20261222" PARTITION OF "` + name + `"."msg" FOR VALUES FROM (1796083200) TO (1798761600)`)
	upToDate(v1)

	v2 := partitionSchema(t, name, byCreatedAt, `
    <variable name="flag" type="bool"/>`)
	exec(gen(v2))
	upToDate(v2)
	exec(`INSERT INTO "` + name + `"."msg_20261222" ("uid", "created_at", "end", "flag") VALUES (1, 1796083200, 0, true)`)

	// "end" 是保留字，pg_get_partkeydef 会给它加引号，比较时不能因此对不上
	for _, tc := range []struct{ partition, want string }{
		{`<partition variable="end" days="30"/>`, `db=PARTITION BY RANGE (created_at) xml=PARTITION BY RANGE ("end")`},
	} {
		if _, err := generate(ctx, partitionSchema(t, name, tc.partition, ""), conn); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("换分区列应该报错 %q，实际: %v", tc.want, err)
		}
	}
	exec(`DROP TABLE "` + name + `"."msg"`)
	byEnd := partitionSchema(t, name, `<partition variable="end" days="30"/>`, "")
	exec(gen(byEnd))
	upToDate(byEnd)

	exec(`DROP TABLE "` + name + `"."msg"; CREATE TABLE "` + name + `"."msg" ("uid" BIGINT NOT NULL)`)
	if _, err := generate(ctx, v1, conn); err == nil || !strings.Contains(err.Error(), "pdb.xml:7: table msg partition mismatch: db=not partitioned") {
		t.Errorf("普通表不能改成分区表，应该报错，实际: %v", err)
	}
}

// TestPartitionNames 分区名 <表名>_YYYYMMDD 也不能超过 63 字节；写法不对时 genddl 也报错。
func TestPartitionNames(t *testing.T) {
	s := partitionSchema(t, "public", byCreatedAt, "")
	s.Tables[0].Name = strings.Repeat("m", 55) // 加上 _YYYYMMDD 是 64
	s.Tables[0].Indexes = nil
	if err := checkSchema(s); err == nil || !strings.Contains(err.Error(), "partition name") {
		t.Errorf("分区名超长应该报错，实际: %v", err)
	}
	s = partitionSchema(t, "public", `<partition variable="uid" days="0"/>`, "")
	if _, err := generateFrom(s, &Database{}); err == nil || !strings.Contains(err.Error(), "pdb.xml:9: table \"msg\": <partition> days=0 must be") {
		t.Errorf("days 不对应该报错，实际: %v", err)
	}
}
