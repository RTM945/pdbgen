package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pdbgen/readxml"
)

// TestSymbolConflicts 生成出来会重复声明的写法在写文件之前报错，说清是哪张表的哪一列、哪个索引、撞的是哪个名字。
func TestSymbolConflicts(t *testing.T) {
	table := func(name, bean, columns, extra string) string {
		return `
  <bean name="` + bean + `">
    <variable name="id" type="int64"/>
    ` + columns + `
  </bean>
  <table name="` + name + `" bean="` + bean + `" lock="none">
    <primaryKey variable="id" autoIncrement="true"/>
    ` + extra + `
  </table>`
	}
	const uid, idx, on = `<variable name="uid" type="int64"/>`, `<variable name="idx" type="int32"/>`, `<variable name="on" type="bool"/>`
	for _, tc := range []struct{ name, tables, want string }{
		{"setter 和 getter", table("claim", "Claim", `<variable name="state" type="int32"/><variable name="setState" type="int32"/>`, ""),
			`pdb.xml:4: table "claim": the generated name Claim.SetState is declared twice (table "claim" column "state" on line 4, table "claim" column "setState" on line 4)`},
		{"getter 和 getter", table("claim", "Claim", `<variable name="fooBar" type="int32"/><variable name="foo__bar" type="int32"/>`, ""),
			`the generated name Claim.FooBar is declared twice`},
		{"部分索引和 GetAll", table("claim", "Claim", uid+on, `<index variable="uid" where="on=true" unique="true" method="All"/>`),
			`pdb.xml:8: table "claim": the generated name claim.GetAll is declared twice (table "claim" index method "All" on line 8)`},
		{"两张表的访问变量", table("user_mail", "Mail", uid, "") + table("user__mail", "Mail2", uid, ""),
			`the generated name UserMailTable is declared twice (table "user_mail" on line 6, table "user__mail" on line 14)`},
		{"两张表的列常量", table("mail", "Mail", `<variable name="boxIdx" type="int32"/>`, "") + table("mail_box", "MailBox", idx, ""),
			`the generated name dirtyMailBoxIdx is declared twice (table "mail" column "boxIdx" on line 4, table "mail_box" column "idx" on line 12)`},
		{"类型和别的表的 Select 链", table("mail", "Mail", uid, `<index variable="uid,id"/>`) + table("other", "MailSelectByUid", uid, ""),
			`the generated name MailSelectByUid is declared twice`},
		{"类型和包里的 DBName", table("receipt", "DBName", uid, ""),
			`pdb.xml:2: table "receipt": the generated name DBName is declared twice (pdb.pdb.go, table "receipt" bean "DBName" on line 2)`},
		{"转换之后是 DBName", table("mail", "Mail", uid, "") + table("receipt", "d_bName", uid, ""),
			`pdb.xml:10: table "receipt": the generated name DBName is declared twice (pdb.pdb.go, table "receipt" bean "d_bName" on line 10)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			schemaFile, old := filepath.Join(dir, "pdb.xml"), filepath.Join(dir, "ptable", "claim.pdb.go")
			for path, content := range map[string]string{schemaFile: "<pdb>" + tc.tables + "\n</pdb>", old: header + "\n// 上一次生成的\n"} {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			err := run(schemaFile, new(strings.Builder))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("期望 %q，实际 %v", tc.want, err)
			}
			entries, _ := os.ReadDir(filepath.Dir(old))
			if data, _ := os.ReadFile(old); len(entries) != 1 || !strings.Contains(string(data), "上一次生成的") {
				t.Errorf("报错时不应该动任何文件，实际 %v:\n%s", entries, data)
			}
		})
	}
}

// TestSameNameInDifferentScopes 不同作用域里的同名是合法的：两张表的同名列，列和别的表同名。
func TestSameNameInDifferentScopes(t *testing.T) {
	s := probeSchema([]readxml.Variable{{Name: "uid", Type: "int64"}, {Name: "mail", Type: "string"}, {Name: "set", Type: "int32"}, {Name: "all", Type: "bool"}},
		readxml.Index{Variable: "uid"}, readxml.Index{Variable: "all"})
	mail := s.Beans[0]
	mail.Name = "Mail"
	s.Beans = append(s.Beans, mail)
	s.Tables = append(s.Tables, readxml.Table{Name: "mail", Bean: "Mail", Lock: readxml.NoLock, PrimaryKey: s.Tables[0].PrimaryKey, Indexes: s.Tables[0].Indexes})
	if _, err := generateAll(s); err != nil {
		t.Fatal(err)
	}
}
