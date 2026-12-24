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
<partition variable="createdAt" interval="720h"/>
<index variable="uid,createdAt" unique="true"/>
<index variable="uid"/>
</table>`, nil},
		{"主键没有分区列", `<table name="msg" bean="Msg">
<primaryKey variable="uid,seq"/>
<partition variable="createdAt" interval="720h"/>
</table>`, []string{`9:the primary key of a partitioned table must include the partition column "createdAt"`}},
		{"自增主键", `<table name="msg" bean="Msg">
<primaryKey variable="createdAt" autoIncrement="true"/>
<partition variable="createdAt" interval="720h"/>
</table>`, []string{"9:the primary key of a partitioned table cannot auto-increment"}},
		{"分区列、主键列不存在，主键列重复", `<table name="msg" bean="Msg">
<primaryKey variable="uid,uid,nope"/>
<partition variable="nope" interval="720h"/>
</table>`, []string{`10:partition column "nope" is not in the bean`, `9:duplicate primary key column "uid"`, `9:primary key column "nope" is not in the bean`}},
		{"类型、by、lock、唯一索引", `<table name="msg" bean="Msg" lock="uid">
<primaryKey variable="uid,content"/>
<partition variable="content" interval="0" start="2026-01-05T08:00:00Z"/>
<index variable="uid,seq" unique="true"/>
</table>`, []string{`10:<partition> interval=0s must be a multiple of 24h, from 24h to 87840h`, `10:<partition> start="2026-01-05T08:00:00Z" must be a date`, `10:partition column "content" is string`, "8:a partitioned table is append-only", "11:unique index (uid,seq) of a partitioned table"}},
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
<partition variable="createdAt" interval="720h" by="month"/>
</table></pdb>`)
	if err == nil {
		t.Fatal("应该报错")
	}
	for _, want := range []string{"pdb.xml:10: <partition> is missing attribute interval", "pdb.xml:11: <partition> has an unknown attribute by", `pdb.xml:11: <table name="msg"> has more than one <partition>`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误里应该有 %q，实际:\n%v", want, err)
		}
	}
}

// TestPartitionInterval 间隔必须是整天，1 到 3660 天；不截断、不四舍五入。
func TestPartitionInterval(t *testing.T) {
	check := func(attr string) ([]Problem, *Partition, error) {
		s, err := parse(partitionBean + `<table name="msg" bean="Msg">
<primaryKey variable="uid,createdAt"/>
<partition variable="createdAt" ` + attr + `/>
</table></pdb>`)
		if err != nil {
			return nil, nil, err
		}
		return CheckPartition(&s.Beans[0], s.Tables[0]), s.Tables[0].Partition, nil
	}

	for value, days := range map[string]int{"24h": 1, "168h": 7, "720h": 30, "87840h": 3660, "1440m": 1, " 47h60m ": 2} {
		problems, p, err := check(`interval="` + value + `"`)
		if err != nil || len(problems) != 0 || p.Interval != time.Duration(days)*24*time.Hour {
			t.Errorf("interval=%q 应该是 %d 天，实际 %+v %v %v", value, days, p, problems, err)
		}
	}

	// 是合法的时长，但不能当分区间隔
	for value, printed := range map[string]string{
		"0": "0s", "0s": "0s", "1ns": "1ns", "12h": "12h0m0s", "36h": "36h0m0s", "87864h": "87864h0m0s", "87840h1ns": "87840h0m0.000000001s",
		"23h59m59.999999999s": "23h59m59.999999999s", "24h1ns": "24h0m0.000000001s", "720h1ms": "720h0m0.001s",
	} {
		problems, _, err := check(`interval="` + value + `"`)
		want := "<partition> interval=" + printed + " must be a multiple of 24h, from 24h to 87840h"
		if err != nil || len(problems) != 1 || problems[0].Line != 10 || problems[0].Message != want {
			t.Errorf("interval=%q: 期望第 10 行 %q，实际 %v %v", value, want, problems, err)
		}
	}

	// 读 pdb.xml 时就报错
	for attr, want := range map[string]string{
		`interval="30"`:             `<partition> attribute interval="30" is not a valid duration: missing unit`,
		`interval="30d"`:            `<partition> attribute interval="30d" is not a valid duration: unknown unit "d"`,
		`interval="-24h"`:           `<partition> attribute interval="-24h" is not a valid duration: it must not be negative`,
		`interval=""`:               `<partition> attribute interval="" is not a valid duration: the value is empty`,
		``:                          `<partition> is missing attribute interval`,
		`days="30"`:                 `<partition> has an unknown attribute days`,
		`interval="720h" days="30"`: `<partition> has an unknown attribute days`,
	} {
		if _, _, err := check(attr); err == nil || !strings.HasPrefix(err.Error(), "pdb.xml:10: "+want) {
			t.Errorf("%s: 期望 %q，实际 %v", attr, want, err)
		}
	}
}
