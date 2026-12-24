package readxml

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestLoadSchemaRepoFile 仓库里的 pdb.xml 能读，值和行号都对。
func TestLoadSchemaRepoFile(t *testing.T) {
	s, err := LoadSchema("../internal/example/pdb.xml")
	if err != nil {
		t.Fatal(err)
	}
	if s.File != "../internal/example/pdb.xml" || s.Package != "ptable" || s.PoolMaxConns != 100 || s.LockTimeout != time.Second || !s.ShowSQL {
		t.Fatalf("根元素的属性没读对: %+v", s)
	}
	if len(s.Beans) == 0 || len(s.Tables) == 0 {
		t.Fatalf("没读到 bean / table")
	}
	for _, b := range s.Beans {
		if b.Line == 0 || len(b.Variables) == 0 || b.Variables[0].Line <= b.Line {
			t.Fatalf("bean %s 的行号不对: %+v", b.Name, b)
		}
	}
	for _, tb := range s.Tables {
		if tb.Line == 0 || tb.PrimaryKey == nil || tb.PrimaryKey.Line <= tb.Line {
			t.Fatalf("table %s 的行号不对: %+v", tb.Name, tb)
		}
		if want := map[string]string{"user": "id", "user_red_envelope": "uid", "user_mail": "uid", "user_gm_mail": NoLock}[tb.Name]; tb.Lock != want {
			t.Fatalf("table %s 的 lock 应该是 %q，实际 %q", tb.Name, want, tb.Lock)
		}
	}
}

const validTable = `
  <bean name="Probe">
    <variable name="id" type="int64"/> 自增
    <variable name="uid" type="int64"/>
  </bean>
  <table name="probe" bean="Probe">
    <primaryKey variable="id" autoIncrement="true" start="1000"/>
    <index variable="uid" unique="true" batch="true"/>
  </table>
`

func parse(src string) (*Schema, error) {
	return ParseSchema(strings.NewReader(src), "pdb.xml")
}

// TestParseSchemaValid 注释文字、XML 注释都不影响；值的两边可以有空白。
func TestParseSchemaValid(t *testing.T) {
	s, err := parse(`<?xml version="1.0" encoding="UTF-8"?>
<!-- 测试用 -->
<pdb url="postgres://x" poolMaxConns=" 8 " showSQL="true">` + validTable + `</pdb>`)
	if err != nil {
		t.Fatal(err)
	}
	pk := s.Tables[0].PrimaryKey
	if s.PoolMaxConns != 8 || !s.ShowSQL || pk.Variable != "id" || !pk.AutoIncrement || pk.Start != 1000 ||
		!s.Tables[0].Indexes[0].Unique || !s.Tables[0].Indexes[0].Batch || s.Beans[0].Line != 4 || s.Beans[0].Variables[0].Line != 5 {
		t.Fatalf("没读对: %+v / %+v / %+v", s, s.Tables[0], s.Beans[0])
	}
}

// TestParseSchemaRejects 拼错、写错的地方都报错，带行号，不再被悄悄忽略。
func TestParseSchemaRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		want []string
	}{
		{"unique 拼错", `<pdb>
  <bean name="Probe"><variable name="id" type="int64"/></bean>
  <table name="probe" bean="Probe">
    <primaryKey variable="id" autoIncrement="true"/>
    <index variable="id" uniqe="true"/>
  </table>
</pdb>`, []string{"pdb.xml:5: <index> has an unknown attribute uniqe"}},
		{"根元素的属性拼错", `<pdb poolMaxConn="3" statementTimeOut="10s">` + validTable + `</pdb>`, []string{
			"pdb.xml:1: <pdb> has an unknown attribute poolMaxConn",
			"<pdb> has an unknown attribute statementTimeOut",
		}},
		{"完全不认识的属性", `<pdb sensitive="true">` + validTable + `</pdb>`, []string{"unknown attribute sensitive"}},
		{"元素名写错", `<pdb>` + validTable + `<table name="t" bean="Probe"><indexes variable="uid"/></table></pdb>`,
			[]string{"unknown element <indexes> in <table>"}},
		{"pdb 下不认识的元素", `<pdb><beans/></pdb>`, []string{"pdb.xml:1: unknown element <beans> in <pdb>"}},
		{"整数写错", `<pdb poolMaxConns="abc">` + validTable + `</pdb>`, []string{`<pdb> attribute poolMaxConns="abc" is not a valid integer`}},
		{"整数越界", `<pdb poolMaxConns="3000000000">` + validTable + `</pdb>`, []string{"poolMaxConns"}},
		{"整数属性写成时长", `<pdb poolMaxConns="5s">` + validTable + `</pdb>`, []string{`<pdb> attribute poolMaxConns="5s" is not a valid integer`}},
		{"布尔值写错", `<pdb showSQL="yes">` + validTable + `</pdb>`, []string{`showSQL="yes" is not a valid boolean`}},
		{"缺少属性", `<pdb><bean name="Probe"><variable name="id"/></bean></pdb>`, []string{"<variable> is missing attribute type"}},
		{"属性为空", `<pdb><bean name=""/></pdb>`, []string{"<bean> is missing attribute name"}},
		{"两个主键", `<pdb><table name="t" bean="B"><primaryKey variable="id"/>
<primaryKey variable="id"/></table></pdb>`, []string{`pdb.xml:2: <table name="t"> has more than one <primaryKey>`}},
		{"叶子元素有子元素", `<pdb><bean name="B"><variable name="id" type="int64"><x/></variable></bean></pdb>`,
			[]string{"<variable> cannot contain <x>"}},
		{"根元素不对", `<xdb/>`, []string{"the root element must be <pdb>, got <xdb>"}},
		{"XML 语法错误", "<pdb>\n<bean name=\"B\">\n</pdb>", []string{"pdb.xml", "line 3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parse(tc.src)
			if err == nil {
				t.Fatal("应该报错")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("错误里应该有 %q，实际:\n%v", want, err)
				}
			}
		})
	}
}

// TestParseSchemaReportsAllErrors 一次把所有错误都报出来，按出现的顺序。
func TestParseSchemaReportsAllErrors(t *testing.T) {
	_, err := parse(`<pdb showSQL="yes">
  <bean name="B">
    <variable name="id" typ="int64"/>
  </bean>
  <table name="t" bean="B" lock2="uid"/>
</pdb>`)
	if err == nil {
		t.Fatal("应该报错")
	}
	lines := strings.Split(err.Error(), "\n")
	want := []string{"pdb.xml:1:", "pdb.xml:3:", "pdb.xml:3:", "pdb.xml:5:"}
	if len(lines) != len(want) {
		t.Fatalf("应该报 %d 个错误，实际:\n%v", len(want), err)
	}
	for i, prefix := range want {
		if !strings.HasPrefix(lines[i], prefix) {
			t.Fatalf("第 %d 个错误应该以 %s 开头，实际:\n%v", i+1, prefix, err)
		}
	}
}

// TestParseSchemaLineOfMultilineTag 开始标签跨好几行时，报的是标签的第一行。
func TestParseSchemaLineOfMultilineTag(t *testing.T) {
	_, err := parse(`<?xml version="1.0"?>
<pdb url="postgres://x"
     genOutput="./ptable"
     poolMaxConn="3">
</pdb>`)
	if err == nil || !strings.HasPrefix(err.Error(), "pdb.xml:2: ") {
		t.Fatalf("应该报在第 2 行（<pdb 所在的行），实际: %v", err)
	}
}

func TestVectorDims(t *testing.T) {
	for typ, want := range map[string]int{
		"vector(1)": 1, "vector(16000)": 16000,
		"vector": 0, "vector()": 0, "vector(0)": 0, "vector(-1)": 0, "vector(16001)": 0, "vector( 3)": 0, "vector(03)": 0, "vector(3": 0, "int64": 0,
	} {
		dims, ok := VectorDims(typ)
		if ok != (want > 0) || ok && dims != want {
			t.Errorf("VectorDims(%q) = %d, %v，期望 %d", typ, dims, ok, want)
		}
	}
}

// durationAttrs 是根元素上全部的时长属性。
var durationAttrs = map[string]func(*Schema) time.Duration{
	"poolMaxConnLifetime":             func(s *Schema) time.Duration { return s.PoolMaxConnLifetime },
	"poolMaxConnIdleTime":             func(s *Schema) time.Duration { return s.PoolMaxConnIdleTime },
	"poolHealthCheckPeriod":           func(s *Schema) time.Duration { return s.PoolHealthCheckPeriod },
	"statementTimeout":                func(s *Schema) time.Duration { return s.StatementTimeout },
	"idleInTransactionSessionTimeout": func(s *Schema) time.Duration { return s.IdleInTransactionSessionTimeout },
	"lockTimeout":                     func(s *Schema) time.Duration { return s.LockTimeout },
	"transactionTimeout":              func(s *Schema) time.Duration { return s.TransactionTimeout },
	"serverTransactionTimeout":        func(s *Schema) time.Duration { return s.ServerTransactionTimeout },
	"commitTimeout":                   func(s *Schema) time.Duration { return s.CommitTimeout },
	"slowSQL":                         func(s *Schema) time.Duration { return s.SlowSQL },
}

// TestParseSchemaDurations 时长是 time.ParseDuration 的写法，精度不丢；没写和 0 都是 0。
func TestParseSchemaDurations(t *testing.T) {
	for attr, get := range durationAttrs {
		for value, want := range map[string]time.Duration{
			"300µs": 300 * time.Microsecond, "300us": 300 * time.Microsecond, "1ns": 1,
			"200ms": 200 * time.Millisecond, "1.5s": 1500 * time.Millisecond, "1.5ms": 1500 * time.Microsecond,
			"1m30s": 90 * time.Second, "1h": time.Hour, " 5s\n": 5 * time.Second,
			"0": 0, "0s": 0,
			"9223372036854775807ns": 1<<63 - 1,
		} {
			s, err := parse(fmt.Sprintf(`<pdb %s="%s"/>`, attr, value))
			if err != nil {
				t.Errorf("%s=%q: %v", attr, value, err)
				continue
			}
			for other, get := range durationAttrs {
				if other != attr && get(s) != 0 {
					t.Errorf("只写了 %s，%s 却是 %v", attr, other, get(s))
				}
			}
			if got := get(s); got != want {
				t.Errorf("%s=%q: 期望 %v，实际 %v", attr, value, want, got)
			}
		}
	}
}

// TestParseSchemaRejectsDurations 空值、负数、没有单位、溢出、不认识的单位都报错，写明属性、原值和原因，不说成整数写错。
func TestParseSchemaRejectsDurations(t *testing.T) {
	for attr := range durationAttrs {
		for _, tc := range []struct{ value, reason string }{
			{"", "the value is empty"},
			{"  ", "the value is empty"},
			{"-5s", "must not be negative"},
			{"-1ns", "must not be negative"},
			{"5000", "missing unit"},
			{"3600", "missing unit"},
			{"1.5", "missing unit"},
			{"9223372036854775808ns", "invalid duration"},
			{"2562048h", "invalid duration"},
			{"1d", `unknown unit "d"`},
			{"2w", `unknown unit "w"`},
			{"5 s", `unknown unit " s"`},
			{"5S", `unknown unit "S"`},
			{"abc", "invalid duration"},
		} {
			_, err := parse(fmt.Sprintf("<!-- 第 1 行 -->\n<pdb\n  %s=%q/>", attr, tc.value))
			prefix := fmt.Sprintf("pdb.xml:2: <pdb> attribute %s=%q is not a valid duration: ", attr, tc.value)
			if err == nil || !strings.HasPrefix(err.Error(), prefix) || !strings.Contains(err.Error(), tc.reason) || strings.Contains(err.Error(), "integer") {
				t.Errorf("期望以 %q 开头、包含 %q，实际: %v", prefix, tc.reason, err)
			}
		}
	}
}

// TestParseSchemaRejectsOldDurations 毫秒写法的旧属性名都不认识，新旧一起写也报错。
func TestParseSchemaRejectsOldDurations(t *testing.T) {
	for attr := range durationAttrs {
		want := fmt.Sprintf("pdb.xml:1: <pdb> has an unknown attribute %sMs", attr)
		for _, src := range []string{
			fmt.Sprintf(`<pdb %sMs="5000"/>`, attr),
			fmt.Sprintf(`<pdb %sMs="5s"/>`, attr),
			fmt.Sprintf(`<pdb %s="5s" %sMs="5000"/>`, attr, attr),
		} {
			if _, err := parse(src); err == nil || err.Error() != want {
				t.Errorf("%s: 期望 %q，实际: %v", src, want, err)
			}
		}
	}
}

// TestParseSchemaReportsAllDurationErrors 时长的错误和别的错误一起报，重复的属性照样报。
func TestParseSchemaReportsAllDurationErrors(t *testing.T) {
	_, err := parse(`<pdb lockTimeout="5" slowSQL="" statementTimeout="1s" statementTimeout="2s" commitTimeoutMs="1" poolMaxConns="x">
  <table name="t" bean="B">
    <partition variable="createdAt" interval="30d"/>
  </table>
</pdb>`)
	if err == nil {
		t.Fatal("应该报错")
	}
	want := []string{
		`pdb.xml:1: <pdb> attribute lockTimeout="5" is not a valid duration: missing unit`,
		`pdb.xml:1: <pdb> attribute slowSQL="" is not a valid duration: the value is empty`,
		`pdb.xml:1: <pdb> has attribute statementTimeout twice`,
		`pdb.xml:1: <pdb> has an unknown attribute commitTimeoutMs`,
		`pdb.xml:1: <pdb> attribute poolMaxConns="x" is not a valid integer`,
		`pdb.xml:3: <partition> attribute interval="30d" is not a valid duration: unknown unit "d"`,
	}
	if lines := strings.Split(err.Error(), "\n"); !slices.EqualFunc(lines, want, strings.HasPrefix) {
		t.Fatalf("期望依次是:\n%s\n实际:\n%v", strings.Join(want, "\n"), err)
	}
}
