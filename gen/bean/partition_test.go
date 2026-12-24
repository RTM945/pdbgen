package main

import (
	"strings"
	"testing"
)

// partitionXML 是一张分区表，extra 放在 <table> 里。
func partitionXML(bean, extra string) string {
	return `<pdb>
  <bean name="Msg">
    <variable name="uid" type="int64"/>
    <variable name="seq" type="int64"/>
    <variable name="createdAt" type="int64"/>
    <variable name="flag" type="bool"/>` + bean + `
  </bean>
  <table name="msg" bean="Msg">
    <primaryKey variable="uid,seq,createdAt"/>
    <partition variable="createdAt" interval="720h"/>` + extra + `
  </table>
</pdb>`
}

// TestGeneratePartitionedTable 没有给分区列等值的查询都必须给它的范围；不生成修改、删除和扫全表的方法。
func TestGeneratePartitionedTable(t *testing.T) {
	src := generate(t, parseSchema(t, partitionXML("", `
    <index variable="uid,createdAt"/>
    <index variable="createdAt,flag"/>
    <index variable="seq"/>
    <index where="flag=true" method="Flagged"/>`)))
	mustContain(t, src,
		"func (t msg) GetByUidSeqCreatedAt(ctx context.Context, uid int64, seq int64, createdAt int64) *Msg {",
		"func (t msg) ListByUidCreatedAt(ctx context.Context, uid int64, createdAt int64) []*Msg {", // 含分区列
		"func (t msg) ListBySeq(ctx context.Context, seq int64, createdAtFrom, createdAtTo int64) []*Msg {",
		`WHERE \"seq\" = $1 AND \"created_at\" BETWEEN $2 AND $3"`,
		"func (t msg) ListFlagged(ctx context.Context, createdAtFrom, createdAtTo int64) []*Msg {",
		`WHERE \"created_at\" BETWEEN $1 AND $2 AND \"flag\""`,
		"func (s MsgSelectByUid) CreatedAtBetween(from, to int64) MsgSelectByUidCreatedAtBetween {",
		"func (s MsgSelectByUidCreatedAtBetween) WhereSeq(op string, v int64) MsgSelectByUidWhereSeq {",
		"func (s MsgSelectByUidCreatedAtBetween) OrderByCreatedAt() dbctx.Ordered[*Msg] {",
		`PK:     []string{"\"uid\"", "\"seq\"", "\"created_at\""},`,
		// 分区列的值都要检查：等值的、范围的、Select 入口上等值的（Between 自己会查）
		"createdAt int64) []*Msg {\n\tdbctx.CheckPartitionRange(\"msg\", createdAt, createdAt)\n\tconst query",
		"createdAt int64) *Msg {\n\tdbctx.CheckPartitionRange(\"msg\", createdAt, createdAt)\n\tconst query",
		"createdAtFrom, createdAtTo int64) []*Msg {\n\tdbctx.CheckPartitionRange(\"msg\", createdAtFrom, createdAtTo)\n\tconst query",
		"createdAt int64) MsgSelectByCreatedAt {\n\tdbctx.CheckPartitionRange(\"msg\", createdAt, createdAt)\n",
		"func (t msg) CreatePartitions(ctx context.Context, from, to time.Time) []string {",
	)
	for _, unwanted := range []string{
		"DeleteBy", ") Delete()", "GetAll", "dirty", "CheckPredicate(", "RETURNING",
		"func (s MsgSelectByUid) WhereSeq", "func (s MsgSelectByUid) OrderBy", // 没给范围就不能往下接
		"WhereCreatedAt", // 范围已经在 Between 里给了
	} {
		if strings.Contains(src, unwanted) {
			t.Errorf("不应该生成 %s:\n%s", unwanted, src)
		}
	}
}

// TestGeneratePartitionPeriod interval（换成天数）、start 写进 CreatePartitions；没写 start 就没有这个字段。
func TestGeneratePartitionPeriod(t *testing.T) {
	src := partitionXML("", "")
	got := generate(t, parseSchema(t, src))
	mustContain(t, got, "每 30 天一个分区", "Days:   30,\n\t\t}, from, to)")
	got = generate(t, parseSchema(t, strings.Replace(src, `interval="720h"`, `interval="168h" start="2026-01-05T00:00:00+08:00"`, 1)))
	mustContain(t, got, "Days:   7,\n\t\t\tStart:  time.Unix(1767542400, 0), // 2026-01-05T00:00:00+08:00\n")
	for interval, days := range map[string]string{"24h": "1", "87840h": "3660"} {
		got = generate(t, parseSchema(t, strings.Replace(src, "720h", interval, 1)))
		mustContain(t, got, "每 "+days+" 天一个分区", "Days:   "+days+",\n")
	}
}

// TestGeneratePartitionedTableRejects 分区表写错时带行号报错；没有 <partition> 的表照旧只接受自增主键。
func TestGeneratePartitionedTableRejects(t *testing.T) {
	ok := partitionXML("", "")
	for _, tc := range []struct{ name, src, want string }{
		{"主键没有分区列", strings.Replace(ok, "uid,seq,createdAt", "uid,seq", 1), `pdb.xml:9: table "msg": the primary key of a partitioned table must include the partition column`},
		{"唯一索引没有分区列", partitionXML("", `
    <index variable="seq" unique="true"/>`), `pdb.xml:11: table "msg": unique index (seq) of a partitioned table`},
		{"间隔不是整天", strings.Replace(ok, "720h", "36h", 1), `pdb.xml:10: table "msg": <partition> interval=36h0m0s must be a multiple of 24h, from 24h to 87840h`},
		{"普通表写复合主键", strings.Replace(ok, `<partition variable="createdAt" interval="720h"/>`, "", 1), `primary key "uid,seq,createdAt" is not in the bean`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := generateAll(parseSchema(t, tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("期望报错包含 %q，实际: %v", tc.want, err)
			}
		})
	}
}

// TestPartitionedTableRejectsBatch 分区表的查询还要带分区列的范围，不支持 batch。
func TestPartitionedTableRejectsBatch(t *testing.T) {
	schema := parseSchema(t, partitionXML("", `<index variable="seq" batch="true"/>`))
	if _, err := generateAll(schema); err == nil || !strings.Contains(err.Error(), "or a partitioned table") {
		t.Fatalf("应该报错，实际 %v", err)
	}
}
