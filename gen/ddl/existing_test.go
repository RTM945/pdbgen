package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"pdbgen/readxml"
)

// tempSchema 连上 pdb.xml 里的库，建一个临时 schema，测试结束时删掉。
func tempSchema(t *testing.T) (*pgx.Conn, string) {
	t.Helper()
	base, err := readxml.LoadSchema("../../internal/example/pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := connect(t.Context(), base.URL)
	if err != nil {
		if os.Getenv("PDBGEN_REQUIRE_DB") != "" {
			t.Fatalf("连不上 pdb.xml 里的数据库: %v", err)
		}
		t.Skipf("跳过集成测试，连不上 pdb.xml 里的数据库: %v", err)
	}
	name := fmt.Sprintf("pdbgen_ddl_test_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		if _, err := conn.Exec(context.Background(), `DROP SCHEMA IF EXISTS "`+name+`" CASCADE`); err != nil {
			t.Errorf("删除临时 schema %s 失败: %v", name, err)
		}
		conn.Close(context.Background())
	})
	mustExec(t, conn, `CREATE SCHEMA "`+name+`"`)
	return conn, name
}

func mustExec(t *testing.T, conn *pgx.Conn, sql string) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func probeWith(t *testing.T, schemaName, primaryKey string) *readxml.Schema {
	t.Helper()
	s, err := readxml.ParseSchema(strings.NewReader(`<pdb schema="`+schemaName+`">
  <bean name="Probe"><variable name="id" type="int64"/><variable name="uid" type="int64"/></bean>
  <table name="probe" bean="Probe" lock="uid">
    <primaryKey variable="id" autoIncrement="true" `+primaryKey+`/>
    <index variable="uid" unique="true"/>
  </table>
</pdb>`), "pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestInvalidIndexDetection 名字、列都对得上，但其实不起作用的索引要报错：建到一半失败的（INVALID，唯一约束不生效）、不是 btree 的。
// 手写的表达式索引不归 pdb.xml 管，不影响 genddl。
func TestInvalidIndexDetection(t *testing.T) {
	conn, name := tempSchema(t)
	s := probeWith(t, name, "")
	ddl, err := generate(t.Context(), s, conn)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, ddl)
	table, index := `"`+name+`"."probe"`, `"`+name+`"."idx_probe_uid"`

	mustExec(t, conn, `CREATE INDEX by_hand ON `+table+` ((uid + 1))`)
	if _, err := generate(t.Context(), s, conn); err != nil {
		t.Errorf("手写的表达式索引不应该影响 genddl: %v", err)
	}
	mustExec(t, conn, `DROP INDEX "`+name+`".by_hand`)

	mustExec(t, conn, `DROP INDEX `+index)
	mustExec(t, conn, `INSERT INTO `+table+` (uid) VALUES (1), (1)`)
	if _, err := conn.Exec(t.Context(), `CREATE UNIQUE INDEX CONCURRENTLY idx_probe_uid ON `+table+` (uid)`); err == nil {
		t.Fatal("有重复值，应该建失败")
	}
	if _, err := generate(t.Context(), s, conn); err == nil || !strings.Contains(err.Error(), "pdb.xml:5: table probe index idx_probe_uid is INVALID") {
		t.Errorf("INVALID 的索引应该报错，实际: %v", err)
	}

	s.Tables[0].Indexes[0].Unique = false
	mustExec(t, conn, `DROP INDEX `+index)
	for def, ok := range map[string]bool{
		`USING hash (uid)`:             false,
		`(uid DESC)`:                   false,
		`(uid) INCLUDE (id)`:           false,
		`((uid + 1))`:                  false,
		`(uid) WHERE uid > 0`:          false,
		`(uid) WITH (fillfactor = 70)`: true, // 只是调参数
		`(uid)`:                        true,
	} {
		mustExec(t, conn, `CREATE INDEX idx_probe_uid ON `+table+` `+def)
		if _, err := generate(t.Context(), s, conn); (err == nil) != ok || err != nil && !strings.Contains(err.Error(), "index idx_probe_uid definition mismatch") {
			t.Errorf("%s: 期望通过=%v，实际: %v", def, ok, err)
		}
		mustExec(t, conn, `DROP INDEX `+index)
	}

	// 同名索引建在别的表上（各种占名字的情况见 conflict_test.go）
	mustExec(t, conn, `CREATE TABLE "`+name+`".other (uid bigint)`)
	mustExec(t, conn, `CREATE INDEX idx_probe_uid ON "`+name+`".other (uid)`)
	if _, err := generate(t.Context(), s, conn); err == nil || !strings.Contains(err.Error(), "the name idx_probe_uid is already used by an index on table other") {
		t.Errorf("同名索引在别的表上应该报错，实际: %v", err)
	}
}

// TestAddIdentityToExistingTable 给已有数据的表加自增主键：新行的 id 要接在已有的后面，不然从头开始会撞主键。
func TestAddIdentityToExistingTable(t *testing.T) {
	for _, tc := range []struct {
		name, primaryKey, rows string
		noKey                  bool    // 已有的表连主键都没有
		want                   []int64 // 接着插入的两行的 id
	}{
		{"空表", `start="1000" step="10"`, "", false, []int64{1000, 1010}},
		{"已有的行", "", "(1), (2), (7)", false, []int64{8, 9}},
		{"保持 start 和 step", `start="1000" step="10"`, "(1000), (1010), (1015)", false, []int64{1020, 1030}},
		{"已有的都在 start 前面", `start="1000" step="10"`, "(5)", false, []int64{1000, 1010}},
		{"没有主键的表", "", "(1), (2)", true, []int64{3, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, name := tempSchema(t)
			table := `"` + name + `"."probe"`
			constraint := " CONSTRAINT pk_probe_id PRIMARY KEY"
			if tc.noKey {
				constraint = ""
			}
			mustExec(t, conn, `CREATE TABLE `+table+` (id bigint NOT NULL`+constraint+`)`)
			if tc.rows != "" {
				mustExec(t, conn, `INSERT INTO `+table+` (id) VALUES `+tc.rows)
			}
			s := probeWith(t, name, tc.primaryKey)
			s.Tables[0].Indexes = nil // 已有的行 uid 都是默认值 0，建不了唯一索引
			ddl, err := generate(t.Context(), s, conn)
			if err != nil {
				t.Fatal(err)
			}
			mustExec(t, conn, ddl)
			for _, want := range tc.want {
				var id int64
				if err := conn.QueryRow(t.Context(), `INSERT INTO `+table+` (uid) VALUES (1) RETURNING id`).Scan(&id); err != nil || id != want {
					t.Fatalf("期望 id=%d，实际 id=%d err=%v\n%s", want, id, err, ddl)
				}
			}
			if ddl, err = generate(t.Context(), s, conn); err != nil || strings.Contains(ddl, "ALTER TABLE") || strings.Contains(ddl, "setval") {
				t.Errorf("再跑一次应该无事可做: err=%v\n%s", err, ddl)
			}
		})
	}
}

// TestExistingPrimaryKeyColumn 主键列已经是 identity 时只加主键；不能自动确定怎么改的（带 DEFAULT、表里没有这一列）报错。
func TestExistingPrimaryKeyColumn(t *testing.T) {
	for _, tc := range []struct{ name, column, want string }{
		{"已经是 identity", `id bigint GENERATED ALWAYS AS IDENTITY`, ""},
		{"serial", `id bigserial`, "has a DEFAULT"},
		{"没有主键列", `other bigint`, "cannot add an auto-increment primary key column"},
		{"可空", `id bigint`, "is nullable"},
		{"主键值重复", `id bigint NOT NULL`, "could not create unique index"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, name := tempSchema(t)
			s := probeWith(t, name, "")
			s.Tables[0].Indexes = nil
			mustExec(t, conn, `CREATE TABLE "`+name+`"."probe" (`+tc.column+`)`)
			if tc.name == "主键值重复" { // 只有执行时才知道：主键建不上，整个事务回滚，数据不变
				mustExec(t, conn, `INSERT INTO "`+name+`"."probe" VALUES (1), (1)`)
			}
			ddl, err := generate(t.Context(), s, conn)
			if err == nil {
				if _, err = conn.Exec(t.Context(), ddl); err != nil {
					mustExec(t, conn, `ROLLBACK`)
				}
			}
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("期望 %q，实际 %v\n%s", tc.want, err, ddl)
			}
			if tc.want == "" && strings.Contains(ddl, "GENERATED") {
				t.Errorf("已经是 identity，不应该再加:\n%s", ddl)
			}
		})
	}
}

// TestGenerateRejectsBadSchema genbean 不接受的表结构，genddl 也不输出 SQL（规则在 readxml.Check，这里只看接上了没有）。
func TestGenerateRejectsBadSchema(t *testing.T) {
	s := probeWith(t, "public", "")
	s.Tables[0].Indexes[0].Variable = "nope"
	if ddl, err := generateFrom(s, &Database{}); ddl != "" || err == nil || !strings.Contains(err.Error(), `pdb.xml:5: table "probe": index (nope): column "nope" is not in the bean`) {
		t.Errorf("应该报错、不输出 SQL，实际 err=%v\n%s", err, ddl)
	}
}
