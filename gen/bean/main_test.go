package main

import (
	"strings"
	"testing"

	"pdbgen/readxml"
)

// probeSchema 构造一张 probe 表：主键 id（int64 自增），再加上 vars。
func probeSchema(vars []readxml.Variable, indexes ...readxml.Index) *readxml.Schema {
	return &readxml.Schema{
		Package: "ptable",
		Schema:  "public",
		Beans:   []readxml.Bean{{Name: "Probe", Variables: append([]readxml.Variable{{Name: "id", Type: "int64"}}, vars...)}},
		Tables: []readxml.Table{{
			Name:       "probe",
			Bean:       "Probe",
			Lock:       readxml.NoLock,
			PrimaryKey: &readxml.PrimaryKey{Variable: "id", AutoIncrement: true},
			Indexes:    indexes,
		}},
	}
}

func generate(t *testing.T, schema *readxml.Schema) string {
	t.Helper()
	out, err := generateTable(schema, schema.Tables[0])
	if err != nil {
		t.Fatalf("generateTable failed: %v", err)
	}
	return string(out)
}

func mustContain(t *testing.T, src string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(src, want) {
			t.Fatalf("generated source missing %q:\n%s", want, src)
		}
	}
}

func TestGenerateTableSupportsBoolAndFloats(t *testing.T) {
	src := generate(t, probeSchema([]readxml.Variable{
		{Name: "flag", Type: "bool"},
		{Name: "ratio", Type: "float32"},
		{Name: "score", Type: "float64"},
	}))
	mustContain(t, src,
		"func (o *Probe) SetFlag(v bool)",
		"func (o *Probe) SetRatio(v float32)",
		"func (o *Probe) SetScore(v float64)",
		`"\"flag\"",`, `"\"ratio\"",`, `"\"score\"",`,
		"o.flag,", "o.ratio,", "o.score,",
	)
}

// TestGenerateTableGuardsPredicateColumns 索引查询前检查条件列，按主键查不检查。
func TestGenerateTableGuardsPredicateColumns(t *testing.T) {
	src := generate(t, probeSchema([]readxml.Variable{
		{Name: "uid", Type: "int64"},
		{Name: "actId", Type: "int32"},
	}, readxml.Index{Variable: "uid, actId", Unique: true}))

	mustContain(t, src, `dbctx.CheckPredicate(ctx, "probe", dirtyProbeUid|dirtyProbeActId)`)
	if n := strings.Count(src, "dbctx.CheckPredicate("); n != 1 {
		t.Fatalf("只有索引查询需要检查条件列，实际 %d 处", n)
	}
}

// TestGenerateTablePartialIndex 部分索引：常量写进 SQL，按 method 命名，条件列也进 CheckPredicate。
func TestGenerateTablePartialIndex(t *testing.T) {
	src := generate(t, probeSchema([]readxml.Variable{
		{Name: "uid", Type: "int64"},
		{Name: "workerEnabled", Type: "bool"},
		{Name: "state", Type: "int32"},
	},
		readxml.Index{Where: "workerEnabled=true", Method: "WorkerEnabled"},
		readxml.Index{Variable: "uid", Where: "state=-1, workerEnabled=false", Method: "FailedByUid", Unique: true},
	))
	mustContain(t, src,
		"func (t probe) ListWorkerEnabled(ctx context.Context) []*Probe {",
		"return t.queryWhereWorkerEnabled(ctx, dbctx.ReaderFromCtx(ctx, DBName))",
		`WHERE \"worker_enabled\""`,
		"dbctx.QueryList(ctx, q, query, scanProbe)\n",
		`dbctx.CheckPredicate(ctx, "probe", dirtyProbeWorkerEnabled)`,
		"func (t probe) GetFailedByUid(ctx context.Context, uid int64) *Probe {",
		`WHERE \"uid\" = $1 AND \"state\" = -1 AND NOT \"worker_enabled\""`,
		`dbctx.CheckPredicate(ctx, "probe", dirtyProbeUid|dirtyProbeState|dirtyProbeWorkerEnabled)`,
	)
	// 一个查询只生成一个方法，事务内外都能调，不再有 SelectXxx；部分索引也不进 Select 链。
	for _, unwanted := range []string{"SelectWorkerEnabled", "SelectFailedByUid", "SelectByUid", "WhereUid", "WhereState"} {
		if strings.Contains(src, unwanted) {
			t.Fatalf("不应该生成 %s", unwanted)
		}
	}
}

// TestGenerateTableSelect Select 链按主键和普通索引的前缀生成：每个前缀一个入口（Select / SelectBy<等值列>），
// 入口上只有下一列的 Where / OrderBy；整个索引都等值的（唯一索引 (npcId, kind) 的 SelectByNpcIdKind）、
// 不在索引里的列（state）、部分索引都不生成。列的类型不限（name 是 string）。
func TestGenerateTableSelect(t *testing.T) {
	src := generate(t, probeSchema([]readxml.Variable{
		{Name: "uid", Type: "int64"},
		{Name: "syncSeq", Type: "int64"},
		{Name: "npcId", Type: "int32"},
		{Name: "kind", Type: "int8"},
		{Name: "name", Type: "string"},
		{Name: "state", Type: "int32"},
	},
		readxml.Index{Variable: "uid, syncSeq"},
		readxml.Index{Variable: "uid, name"},
		readxml.Index{Variable: "npcId, kind", Unique: true},
		readxml.Index{Variable: "uid", Where: "state=0", Method: "PendingByUid"},
	))
	mustContain(t, src,
		`var selectTableProbe = dbctx.SelectTable[*Probe]{`,

		"func (t probe) Select(ctx context.Context) ProbeSelect {",
		`return ProbeSelect{dbctx.NewSelect(ctx, &selectTableProbe, "", 0)}`,
		"func (s ProbeSelect) WhereId(op string, v int64) ProbeSelectWhereId {",
		`return ProbeSelectWhereId{s.s.Where("\"id\"", 0, op, v)}`,
		"func (s ProbeSelect) OrderByUid() dbctx.Ordered[*Probe] {",
		"func (s ProbeSelect) OrderByNpcId() dbctx.Ordered[*Probe] {",

		"func (t probe) SelectByUid(ctx context.Context, uid int64) ProbeSelectByUid {",
		`return ProbeSelectByUid{dbctx.NewSelect(ctx, &selectTableProbe, "\"uid\" = $1", dirtyProbeUid, uid)}`,
		"func (s ProbeSelectByUid) WhereSyncSeq(op string, v int64) ProbeSelectByUidWhereSyncSeq {",
		`return ProbeSelectByUidWhereSyncSeq{s.s.Where("\"sync_seq\"", dirtyProbeSyncSeq, op, v)}`,
		"func (s ProbeSelectByUidWhereSyncSeq) AndSyncSeq(op string, v int64) ProbeSelectByUidAndSyncSeq {",
		"func (s ProbeSelectByUidAndSyncSeq) OrderBySyncSeq() dbctx.Ordered[*Probe] {",
		"func (s ProbeSelectByUid) WhereName(op string, v string) ProbeSelectByUidWhereName {",

		"func (t probe) SelectByNpcId(ctx context.Context, npcId int32) ProbeSelectByNpcId {",
		"func (s ProbeSelectByNpcId) OrderByKind() dbctx.Ordered[*Probe] {",
	)
	for _, unwanted := range []string{
		"SelectByNpcIdKind", "SelectByUidSyncSeq", // 整个索引都等值：GetBy… / ListBy…
		"WhereState", "OrderByState", "SelectByState", "SelectPendingByUid", // 不在普通索引里
		"ProbeSelect) WhereSyncSeq", "ProbeSelect) WhereKind", "ProbeSelectByUid) WhereKind", // 不是这个入口的下一列
		"ProbeSelectWhereId) AndUid", "ProbeSelectAndId) AndId", // And 只在 Where 之后、同一列、一次
	} {
		if strings.Contains(src, unwanted) {
			t.Fatalf("不应该生成 %s:\n%s", unwanted, src)
		}
	}
}

// TestBuildTableGenRejects 框架不支持的写法在生成阶段直接报错，而不是生成出编不过或跑不对的代码。
// TestGenerateTableBatch batch="true" 多生成一个最后一列给一组值的查询，其他查询不变；不写就没有。
func TestGenerateTableBatch(t *testing.T) {
	vars := []readxml.Variable{{Name: "uid", Type: "int64"}, {Name: "confId", Type: "int32"}, {Name: "code", Type: "string"}}
	src := generate(t, probeSchema(vars, readxml.Index{Variable: "uid,confId", Batch: true}, readxml.Index{Variable: "code", Unique: true, Batch: true}))
	mustContain(t, src,
		"func (t probe) ListByUidConfId(ctx context.Context, uid int64, confId int32) []*Probe {",
		"func (t probe) ListByUidConfIds(ctx context.Context, uid int64, confIds []int32) []*Probe {",
		`WHERE \"uid\" = $1 AND \"conf_id\" = ANY($2)"`,
		"func (t probe) GetByCode(ctx context.Context, code string) *Probe {",
		"func (t probe) ListByCodes(ctx context.Context, codes []string) []*Probe {",
		`WHERE \"code\" = ANY($1)"`,
		"func (t probe) ListByIds(ctx context.Context, ids []int64) []*Probe {", // 主键的总是有
	)
	if n := strings.Count(src, `dbctx.CheckPredicate(ctx, "probe", dirtyProbeUid|dirtyProbeConfId)`); n != 2 {
		t.Errorf("批量查询也要检查条件列有没有未落库的修改，实际 %d 处", n)
	}
	if src := generate(t, probeSchema(vars, readxml.Index{Variable: "uid,confId"})); strings.Contains(src, "ConfIds") {
		t.Errorf("没写 batch 不应该生成:\n%s", src)
	}
}

func TestBuildTableGenRejects(t *testing.T) {
	str := readxml.Variable{Name: "name", Type: "string"}
	flag := readxml.Variable{Name: "on", Type: "bool"}
	for _, tc := range []struct {
		name   string
		schema *readxml.Schema
		want   string
	}{
		{"int32 主键", func() *readxml.Schema {
			s := probeSchema([]readxml.Variable{str})
			s.Beans[0].Variables[0].Type = "int32"
			return s
		}(), "must be int64 with autoIncrement"},
		{"非自增主键", func() *readxml.Schema {
			s := probeSchema([]readxml.Variable{str})
			s.Tables[0].PrimaryKey.AutoIncrement = false
			return s
		}(), `autoIncrement="true"`},
		{"只有主键", probeSchema(nil), "at least one column"},
		{"Go 关键字", probeSchema([]readxml.Variable{{Name: "type", Type: "int32"}}), "is a Go keyword"},
		{"内部字段", probeSchema([]readxml.Variable{{Name: "deleted", Type: "bool"}}), "is used inside the generated code"},
		{"和 Flusher 方法同名", probeSchema([]readxml.Variable{{Name: "tableName", Type: "string"}}), "is used inside the generated code"},
		{"查询方法的参数名", probeSchema([]readxml.Variable{{Name: "ctx", Type: "string"}}), "is used inside the generated code"},
		{"大写开头", probeSchema([]readxml.Variable{{Name: "Name", Type: "string"}}), "starts with a lowercase letter"},
		{"不支持的类型", probeSchema([]readxml.Variable{{Name: "at", Type: "time.Time"}}), "has unsupported type"},
		{"重复索引", probeSchema([]readxml.Variable{str},
			readxml.Index{Variable: "name"}, readxml.Index{Variable: "name", Unique: true}), "repeats the primary key or another index"},
		{"和主键相同的索引", probeSchema([]readxml.Variable{str}, readxml.Index{Variable: "id", Unique: true}), "repeats the primary key or another index"},
		{"部分索引没有 method", probeSchema([]readxml.Variable{flag}, readxml.Index{Where: "on=true"}), "method"},
		{"method 小写", probeSchema([]readxml.Variable{flag}, readxml.Index{Where: "on=true", Method: "on"}), "method"},
		{"普通索引带 method", probeSchema([]readxml.Variable{str}, readxml.Index{Variable: "name", Method: "Name"}), "only for partial indexes"},
		{"没有 variable 的 unique 部分索引", probeSchema([]readxml.Variable{flag},
			readxml.Index{Where: "on=true", Method: "On", Unique: true}), "cannot be unique"},
		{"条件用了主键", probeSchema([]readxml.Variable{flag}, readxml.Index{Where: "id=1", Method: "One"}), "cannot be used"},
		{"条件列不存在", probeSchema([]readxml.Variable{flag}, readxml.Index{Where: "off=true", Method: "Off"}), "is not in the bean"},
		{"条件列是字符串", probeSchema([]readxml.Variable{str}, readxml.Index{Where: "name=a", Method: "A"}), "only bool and integer types"},
		{"bool 常量写错", probeSchema([]readxml.Variable{flag}, readxml.Index{Where: "on=1", Method: "On"}), "must be true or false"},
		{"整数越界", probeSchema([]readxml.Variable{{Name: "kind", Type: "int8"}},
			readxml.Index{Where: "kind=300", Method: "Big"}), "is not an integer in the range of int8"},
		{"条件重复", probeSchema([]readxml.Variable{flag}, readxml.Index{Where: "on=true, on=false", Method: "On"}), "duplicate variable"},
		{"相同的部分索引", probeSchema([]readxml.Variable{flag},
			readxml.Index{Where: "on=true", Method: "On"}, readxml.Index{Where: "on = true", Method: "On2"}), "repeats the primary key or another index"},
		{"部分索引方法名重复", probeSchema([]readxml.Variable{flag},
			readxml.Index{Where: "on=true", Method: "On"}, readxml.Index{Where: "on=false", Method: "On", Name: "idx_off"}), "is declared twice"},
		{"部分索引方法名和普通索引重复", probeSchema([]readxml.Variable{str, flag},
			readxml.Index{Variable: "name"}, readxml.Index{Where: "on=true", Method: "ByName"}), "is declared twice"},
		{"lock 列不存在", withLock(probeSchema([]readxml.Variable{str}), "uid"), "is not in the bean"},
		{"lock 列不是 int64", withLock(probeSchema([]readxml.Variable{str}), "name"), "must be int64"},
		{"和 foreign 字段同名", probeSchema([]readxml.Variable{{Name: "foreign", Type: "bool"}}), "is used inside the generated code"},
		{"和 LockKey 方法同名", probeSchema([]readxml.Variable{{Name: "lockKey", Type: "int64"}}), "is used inside the generated code"},
		{"Select 入口方法名重复", probeSchema([]readxml.Variable{
			{Name: "uid", Type: "int64"}, {Name: "x", Type: "int64"}, {Name: "y", Type: "int64"}, {Name: "z", Type: "int64"}, {Name: "uidX", Type: "int64"},
		}, readxml.Index{Variable: "uid, x, y"}, readxml.Index{Variable: "uidX, z"}), "SelectByUidX"},
		{"部分索引带 batch", probeSchema([]readxml.Variable{str, flag},
			readxml.Index{Variable: "name", Where: "on=true", Method: "On", Batch: true}), "not supported on a partial index"},
		{"batch 的方法名和别的索引重复", probeSchema([]readxml.Variable{{Name: "code", Type: "string"}, {Name: "codes", Type: "string"}},
			readxml.Index{Variable: "code", Batch: true}, readxml.Index{Variable: "codes"}), "is declared twice"},
		{"和导入的包同名", probeSchema([]readxml.Variable{{Name: "dbctx", Type: "int64"}}), "is used inside the generated code"},
		{"bean 是 Go 关键字", withBean(probeSchema([]readxml.Variable{str}), "type"), `internal type name "type"`},
		{"bean 是内置类型", withBean(probeSchema([]readxml.Variable{str}), "String"), `internal type name "string"`},
		{"bean 是导入的包", withBean(probeSchema([]readxml.Variable{str}), "Context"), `internal type name "context"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := generateAll(tc.schema)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("期望报错包含 %q，实际: %v", tc.want, err)
			}
		})
	}
}

// TestCheckTablesRejectsSharedBean 一个 bean 只能映射一张表。
func TestCheckTablesRejectsSharedBean(t *testing.T) {
	s := probeSchema([]readxml.Variable{{Name: "name", Type: "string"}})
	s.Tables = append(s.Tables, readxml.Table{Name: "probe2", Bean: "Probe", Lock: readxml.NoLock, PrimaryKey: s.Tables[0].PrimaryKey})
	if errs := checkTables(s); len(errs) != 1 || !strings.Contains(errs[0], "a bean can only be used by one table") {
		t.Fatalf("期望拒绝共用 bean，实际: %v", errs)
	}
}

func withBean(s *readxml.Schema, name string) *readxml.Schema {
	s.Beans[0].Name, s.Tables[0].Bean = name, name
	return s
}

func withLock(s *readxml.Schema, lock string) *readxml.Schema {
	s.Tables[0].Lock = lock
	return s
}

// TestGenerateTableLock 声明了 lock 的表：实体实现 dbctx.Owned，SetXxx / Delete 先查 foreign；lock="none" 的表不生成这些。
func TestGenerateTableLock(t *testing.T) {
	vars := []readxml.Variable{{Name: "uid", Type: "int64"}, {Name: "state", Type: "int32"}}
	src := generate(t, withLock(probeSchema(vars), "uid"))
	mustContain(t, src,
		"var _ dbctx.Owned = (*Probe)(nil)",
		`func (o *Probe) LockKey() (string, int64) { return "uid", o.uid }`,
		"func (o *Probe) MarkForeign() { o.foreign = true }",
	)
	// 每个 setter 和 Delete 都要检查
	if n, want := strings.Count(src, "if o.foreign {\n\t\tdbctx.PanicForeign(o)"), len(vars)+1; n != want {
		t.Fatalf("SetXxx 和 Delete 都要检查 foreign，期望 %d 处，实际 %d 处:\n%s", want, n, src)
	}

	plain := generate(t, probeSchema(vars))
	if strings.Contains(plain, "foreign") || strings.Contains(plain, "LockKey") {
		t.Fatalf(`lock="none" 的表不应该生成归属检查:`+"\n%s", plain)
	}
}

// TestUnprotectedPlayerTableRejectsWrite 玩家的表漏写 lock 就生成不出来，也就没有不受保护的写法；写了 lock 的表
// 没持有锁时改不了（运行时见 dbpool 的 TestOwnedRowWithoutLock）。分区表只追加，不用写（partitionXML 就没写）。
func TestUnprotectedPlayerTableRejectsWrite(t *testing.T) {
	_, err := generateAll(parseSchema(t, `<pdb>
  <bean name="Probe"><variable name="id" type="int64"/><variable name="uid" type="int64"/></bean>
  <table name="probe" bean="Probe"><primaryKey variable="id" autoIncrement="true"/></table>
</pdb>`))
	if err == nil || !strings.Contains(err.Error(), `pdb.xml:3: table "probe": missing lock: write lock="uid"`) || !strings.Contains(err.Error(), `lock="none"`) {
		t.Fatalf("漏写 lock 应该报错，带行号和两种写法，实际: %v", err)
	}
	generate(t, parseSchema(t, partitionXML("", "")))
}
