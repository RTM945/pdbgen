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

// vectorSchema 是一张 memory 表，extra 加在 bean 里。
func vectorSchema(t *testing.T, schemaName, extra string) *readxml.Schema {
	t.Helper()
	s, err := readxml.ParseSchema(strings.NewReader(`<pdb schema="`+schemaName+`">
  <bean name="Memory">
    <variable name="id" type="int64"/>
    <variable name="uid" type="int64"/>`+extra+`
  </bean>
  <table name="memory" bean="Memory">
    <primaryKey variable="id" autoIncrement="true"/>
  </table>
</pdb>`), "pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func vectorColumn(typ string) string { return "\n" + `<variable name="embedding" type="` + typ + `"/>` }

// TestVectorColumn 向量列随建表一起建，没有 DEFAULT；给已有的表加、改维数都报错。
func TestVectorColumn(t *testing.T) {
	plain, v3 := vectorSchema(t, "public", ""), vectorSchema(t, "public", vectorColumn("vector(3)"))
	ddl, err := generateFrom(v3, &Database{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "\t\"embedding\" vector(3) NOT NULL\n"; !strings.Contains(ddl, want) {
		t.Errorf("建表语句里应该有 %q:\n%s", want, ddl)
	}
	for _, tc := range []struct {
		schema, base *readxml.Schema
		want         string
	}{
		{v3, plain, "pdb.xml:5: table memory column embedding: cannot add a vector(3) column to an existing table"},
		{vectorSchema(t, "public", vectorColumn("vector(4)")), v3, "type mismatch: db=vector(3) xml=vector(4)"},
	} {
		tables, err := databaseFromSchema(tc.base, "public")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := generateFrom(tc.schema, tables); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("应该报错 %q，实际: %v", tc.want, err)
		}
	}
}

// TestVectorAgainstDatabase 真实 PG 上建表后再跑无事可做，读出来的维数对得上。库里没装 pgvector 时跳过。
func TestVectorAgainstDatabase(t *testing.T) {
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
	var installed bool
	if err := conn.QueryRow(ctx, "SELECT to_regtype('vector') IS NOT NULL").Scan(&installed); err != nil {
		t.Fatal(err)
	}
	if !installed {
		t.Skip("跳过向量列的集成测试：库里没有装 pgvector（超级用户执行 CREATE EXTENSION vector）")
	}
	name := fmt.Sprintf("pdbgen_ddl_vector_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		if _, err := conn.Exec(context.Background(), `DROP SCHEMA IF EXISTS "`+name+`" CASCADE`); err != nil {
			t.Errorf("删除临时 schema %s 失败: %v", name, err)
		}
	})

	s := vectorSchema(t, name, vectorColumn("vector(3)"))
	ddl, err := generate(ctx, s, conn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, ddl); err != nil {
		t.Fatalf("%v\n%s", err, ddl)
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
		t.Errorf("databaseFromSchema 和库里读出来的不一样：%s", diff)
	}
	if ddl, err = generate(ctx, s, conn); err != nil || strings.Contains(ddl, "ALTER TABLE") {
		t.Errorf("再跑一遍应该无事可做，实际: %v\n%s", err, ddl)
	}
}
