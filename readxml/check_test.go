package readxml

import (
	"fmt"
	"strings"
	"testing"
)

// TestCheck 两个生成器共用的检查：每种写错都报出来，带表名和行号；对的不报。
func TestCheck(t *testing.T) {
	const pk = `<primaryKey variable="id" autoIncrement="true"/>`
	const uid = `<variable name="uid" type="int64"/>`
	long := strings.Repeat("a", 64)
	for _, tc := range []struct{ name, columns, table, want string }{
		{"对的", uid + `<variable name="flag" type="bool"/><variable name="e" type="vector(3)"/>`, pk + `<index variable="uid" unique="true"/><index variable="uid" where="flag=true" method="Flagged"/>`, ""},
		{"类型", `<variable name="a" type="uint8"/>`, pk, `2: table "probe": column "a" has unsupported type "uint8"`},
		{"列名", `<variable name="A b" type="int64"/>`, pk, `2: table "probe": column name "A b" must be a Go identifier`},
		{"列重复", uid + uid, pk, `2: table "probe": duplicate column "uid"`},
		{"换成列名后重复", `<variable name="actId" type="int64"/><variable name="act_id" type="int64"/>`, pk, `2: table "probe": columns "actId" and "act_id" have the same name "act_id"`},
		{"列名太长", `<variable name="` + long + `" type="int64"/>`, pk, `2: table "probe": column name "` + long + `" is 64 bytes long`},
		{"没有主键", uid, "", `3: table "probe": missing <primaryKey>`},
		{"主键不在 bean 里", uid, `<primaryKey variable="nope" autoIncrement="true"/>`, `4: table "probe": primary key "nope" is not in the bean`},
		{"主键不自增", uid, `<primaryKey variable="id"/>`, `4: table "probe": primary key "id" must be int64 with autoIncrement="true"`},
		{"主键的 step", uid, `<primaryKey variable="id" autoIncrement="true" step="-1"/>`, `4: table "probe": primary key start and step must be >= 0`},
		{"索引列不存在", uid, pk + `<index variable="nope"/>`, `4: table "probe": index (nope): column "nope" is not in the bean`},
		{"索引列重复", uid, pk + `<index variable="uid,uid"/>`, `4: table "probe": index (uid,uid): duplicate column "uid"`},
		{"索引重复", uid, pk + `<index variable="uid"/><index variable="uid" name="i2"/>`, `4: table "probe": index (uid) repeats the primary key or another index`},
		{"向量索引", `<variable name="e" type="vector(3)"/>`, pk + `<index variable="e"/>`, `4: table "probe": index (e): vector column "e" cannot be in an index`},
		{"部分索引的条件", uid, pk + `<index where="uid=x" method="M"/>`, `4: table "probe": where "uid=x": "x" is not an integer`},
		{"部分索引没有方法名", uid, pk + `<index where="uid=1"/>`, `4: table "probe": partial index (where="uid=1") needs a method name`},
		{"索引和表重名", uid, pk + `<index variable="uid" name="probe"/>`, `4: table "probe": index "probe" has the same name as the table on line 3`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ParseSchema(strings.NewReader(`<pdb><bean name="Probe"><variable name="id" type="int64"/>
`+tc.columns+`</bean>
<table name="probe" bean="Probe">
`+tc.table+`</table></pdb>`), "pdb.xml")
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, p := range Check(s) {
				got = append(got, fmt.Sprintf("%d: %s", p.Line, p.Message))
			}
			switch all := strings.Join(got, "\n"); {
			case tc.want == "" && all != "":
				t.Errorf("不应该报错:\n%s", all)
			case tc.want != "" && (len(got) != 1 || !strings.HasPrefix(all, tc.want)):
				t.Errorf("期望只报 %q，实际:\n%s", tc.want, all)
			}
		})
	}
}
