package readxml

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const partitionBean = `<pdb>
  <bean name="Msg">
    <variable name="uid" type="int64"/>
    <variable name="seq" type="int64"/>
    <variable name="createdAt" type="int64"/>
    <variable name="content" type="string"/>
  </bean>
`

// TestCheckPartition 分区表的写法：对的没有问题，写错的每一处都报出来，行号对。
func TestCheckPartition(t *testing.T) {
	for _, tc := range []struct {
		name  string
		table string // 从第 8 行开始
		want  []string
	}{
		{"写对了", `<table name="msg" bean="Msg">
<primaryKey variable="uid, seq, createdAt"/>
<partition variable="createdAt" days="30"/>
<index variable="uid,createdAt" unique="true"/>
<index variable="uid"/>
</table>`, nil},
		{"主键没有分区列", `<table name="msg" bean="Msg">
<primaryKey variable="uid,seq"/>
<partition variable="createdAt" days="30"/>
</table>`, []string{`9:the primary key of a partitioned table must include the partition column "createdAt"`}},
		{"自增主键", `<table name="msg" bean="Msg">
<primaryKey variable="createdAt" autoIncrement="true"/>
<partition variable="createdAt" days="30"/>
</table>`, []string{"9:the primary key of a partitioned table cannot auto-increment"}},
		{"分区列、主键列不存在，主键列重复", `<table name="msg" bean="Msg">
<primaryKey variable="uid,uid,nope"/>
<partition variable="nope" days="30"/>
</table>`, []string{`10:partition column "nope" is not in the bean`, `9:duplicate primary key column "uid"`, `9:primary key column "nope" is not in the bean`}},
		{"类型、by、lock、唯一索引", `<table name="msg" bean="Msg" lock="uid">
<primaryKey variable="uid,content"/>
<partition variable="content" days="0" start="2026-01-05T08:00:00Z"/>
<index variable="uid,seq" unique="true"/>
</table>`, []string{`10:<partition> days=0 must be between 1 and 3660`, `10:<partition> start="2026-01-05T08:00:00Z" must be a date`, `10:partition column "content" is string`, "8:a partitioned table is append-only", "11:unique index (uid,seq) of a partitioned table"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := parse(partitionBean + tc.table + `</pdb>`)
			if err != nil {
				t.Fatal(err)
			}
			problems := CheckPartition(&s.Beans[0], s.Tables[0])
			if len(problems) != len(tc.want) {
				t.Fatalf("期望 %d 个问题，实际 %v", len(tc.want), problems)
			}
			lines := map[string]int{"8": 8, "9": 9, "10": 10, "11": 11}
			for _, want := range tc.want {
				line, msg, _ := strings.Cut(want, ":")
				if !slices.ContainsFunc(problems, func(p Problem) bool {
					return p.Line == lines[line] && strings.Contains(p.Message, msg)
				}) {
					t.Errorf("应该有 %q，实际 %v", want, problems)
				}
			}
		})
	}
}

// TestPartitionStartTime start 是 UTC 的日期，或者带时区的零点；不是零点的、写错的都报错。
func TestPartitionStartTime(t *testing.T) {
	for start, want := range map[string]int64{
		"":                          time.Time{}.Unix(),
		"2026-01-05":                1767571200,
		"2026-01-05T00:00:00+08:00": 1767571200 - 8*3600,
	} {
		if got, err := (&Partition{Start: start}).StartTime(); err != nil || got.Unix() != want {
			t.Errorf("start=%q: 期望 %d，实际 %d %v", start, want, got.Unix(), err)
		}
	}
	for _, start := range []string{"2026-1-5", "2026-02-30", "2026-01-05T00:00:01Z", "1767571200"} {
		if _, err := (&Partition{Start: start}).StartTime(); err == nil {
			t.Errorf("start=%q 应该报错", start)
		}
	}
}

// TestParseSchemaPartition <partition> 的属性必填，只能有一个。
func TestParseSchemaPartition(t *testing.T) {
	_, err := parse(partitionBean + `<table name="msg" bean="Msg">
<primaryKey variable="createdAt"/>
<partition variable="createdAt"/>
<partition variable="createdAt" days="30" by="month"/>
</table></pdb>`)
	if err == nil {
		t.Fatal("应该报错")
	}
	for _, want := range []string{"pdb.xml:10: <partition> is missing attribute days", "pdb.xml:11: <partition> has an unknown attribute by", `pdb.xml:11: <table name="msg"> has more than one <partition>`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误里应该有 %q，实际:\n%v", want, err)
		}
	}
}
