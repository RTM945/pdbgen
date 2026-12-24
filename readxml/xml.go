package readxml

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Schema 是 pdb.xml：根元素 <pdb> 上是生成参数和运行时参数，下面是 <bean> 和 <table>。
// 由 LoadSchema 读出；属性名见 parse.go 里各元素的属性表。
type Schema struct {
	File string // 读的是哪个文件，报错时用

	URL string
	// Name 是这个库的名字，生成成包里的 DBName，运行时检查事务、查询有没有连错库（见 dbctx.SQLTxFromCtx）。
	// 一个进程连几个库时，每个 pdb.xml 写一个不同的 name；只连一个库可以不写。
	Name      string
	GenOutput string
	Schema    string
	Package   string

	PoolMaxConns int32
	PoolMinConns int32

	// 时长在 pdb.xml 里一律是 time.ParseDuration 的写法（200ms、1m30s），必须带单位；没写和 0 一样，表示用默认值
	PoolMaxConnLifetime   time.Duration
	PoolMaxConnIdleTime   time.Duration
	PoolHealthCheckPeriod time.Duration

	StatementTimeout                time.Duration
	IdleInTransactionSessionTimeout time.Duration
	LockTimeout                     time.Duration

	// TransactionTimeout 一次 Procedure（BEGIN 到 COMMIT）或 dbpool.Query 回调的客户端总时长上限。
	// statement_timeout 只管单条语句，管不住"很多条语句加起来很慢"；
	// PG 17 之前也没有事务级的 GUC，所以只能在客户端这边包一层。
	TransactionTimeout time.Duration

	// ServerTransactionTimeout 是服务端的 transaction_timeout（PG 17+），拼进 BEGIN 兜底：
	// 客户端预算到期后 pgx 会断开连接、发取消请求，但不保证送达，送不到时服务端的事务靠它结束。超时时服务端断开整个会话（FATAL）。
	// 0 不下发（PG 17 之前的库没有这个参数，下发了每个事务都会失败）；配了就必须大于 TransactionTimeout。
	ServerTransactionTimeout time.Duration

	// CommitTimeout 等 COMMIT / ROLLBACK 结果的上限，0 表示用默认值（dbpool.Config.CommitTimeout）。
	CommitTimeout time.Duration

	ShowSQL bool

	// SlowSQL 执行时间达到它的语句记 Warn 日志，失败的记 Error，不需要打开 showSQL；0 表示不记（dbpool.Config.SlowSQL）。
	SlowSQL time.Duration

	AppName string

	Beans  []Bean
	Tables []Table
}

type Bean struct {
	Name      string
	Variables []Variable
	Line      int
}

type Variable struct {
	Name string
	Type string
	Line int
}

// NoLock 是 lock 属性的一个值：这张表的行不归哪把锁管，框架不检查。
const NoLock = "none"

type Table struct {
	Name string
	Bean string
	// Lock 是保护每一行的锁所在的列（bean 里的 int64 变量，比如 uid）：行的修改要持有
	// key 等于这一列的值的 bigint 咨询锁，没持有时这一行只读。不归哪把锁管的表写 NoLock。
	// 空表示没写：普通表必须写明，genbean 报错；分区表只追加，不写。见 docs/design.md 2.8。
	Lock       string
	PrimaryKey *PrimaryKey
	Indexes    []Index
	Partition  *Partition // 非 nil 是分区的只追加表，见 CheckPartition
	Line       int
}

type PrimaryKey struct {
	// Variable 是主键的列。只有分区表可以写几列（逗号分隔），见 Variables。
	Variable      string
	AutoIncrement bool
	Start         int64
	Step          int64
	// Name 是主键约束的名字，空表示 pk_<表名>_<列名>。只有 genddl 用。
	Name string
	Line int
}

// Variables 是主键的各列。
func (pk *PrimaryKey) Variables() []string { return SplitTrimSpace(pk.Variable) }

type Index struct {
	Variable string
	Unique   bool
	// Where 非空就是部分索引（CREATE INDEX ... WHERE）：逗号分隔的 变量=常量，之间是 AND，见 ParseWhere。
	// 这时 Variable 可以为空（索引建在主键上，查询没有参数）。
	Where string
	// Method 是部分索引生成的方法名：List<Method>，unique 时 Get<Method>。
	// 只用于部分索引，必填；普通索引的方法名由列名拼出。
	Method string
	// Name 是索引的名字，空表示 idx_<表名>_<列名>（部分索引是 idx_<表名>_where_<method>）。只有 genddl 用：
	// 拼出来的名字超过 PostgreSQL 的 63 字节时，用它起一个短的。
	Name string
	// Batch 另外生成一个最后一列给一组值的查询（= ANY）：uid,confId 是 ListByUidConfIds(ctx, uid, confIds)。只有 genbean 用。
	Batch bool
	Line  int
}

// Condition 是部分索引 where 里的一个条件：列 = 常量。
type Condition struct {
	Variable string // bean 里的变量名
	Column   string // 列名（snake_case，不带引号）
	Value    string // bool 列是 true / false，整数列是规范化后的十进制整数
	Bool     bool
}

// SQL 返回这个条件的 SQL 片段，quote 给列名加引号。
// bool 列写成 col / NOT col：PostgreSQL 基本原样存进索引定义，查询里写成同样的形式，规划器才能认出能用这个索引。
func (c Condition) SQL(quote func(string) string) string {
	switch {
	case c.Bool && c.Value == "true":
		return quote(c.Column)
	case c.Bool:
		return "NOT " + quote(c.Column)
	}
	return quote(c.Column) + " = " + c.Value
}

// WhereSQL 把条件用 AND 连起来。
func WhereSQL(conds []Condition, quote func(string) string) string {
	parts := make([]string, len(conds))
	for i, c := range conds {
		parts[i] = c.SQL(quote)
	}
	return strings.Join(parts, " AND ")
}

// intBits 是整数类型的位数，校验常量范围用。
var intBits = map[string]int{"int64": 64, "int32": 32, "int16": 16, "int8": 8}

// ParseWhere 解析部分索引的 where（如 "workerEnabled=true"、"state=0, kind=2"）。
// 只支持 bool 和整数列（常量写进 SQL，查询和索引条件要逐字一致，字符串和浮点数的写法太多，不支持）；
// 不能用主键，同一列只能出现一次。
func ParseWhere(bean *Bean, primaryKey, where string) ([]Condition, error) {
	types := make(map[string]string, len(bean.Variables))
	for _, v := range bean.Variables {
		types[v.Name] = v.Type
	}
	var conds []Condition
	seen := map[string]bool{}
	for _, part := range SplitTrimSpace(where) {
		name, value, ok := strings.Cut(part, "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || name == "" || value == "" {
			return nil, fmt.Errorf("where %q: %q is not in the form variable=constant", where, part)
		}
		typ, ok := types[name]
		switch {
		case !ok:
			return nil, fmt.Errorf("where %q: variable %q is not in the bean", where, name)
		case name == primaryKey:
			return nil, fmt.Errorf("where %q: the primary key %q cannot be used", where, name)
		case seen[name]:
			return nil, fmt.Errorf("where %q: duplicate variable %q", where, name)
		}
		seen[name] = true
		c := Condition{Variable: name, Column: SnakeCase(name)}
		switch {
		case typ == "bool":
			if value != "true" && value != "false" {
				return nil, fmt.Errorf("where %q: bool variable %q must be true or false", where, name)
			}
			c.Value, c.Bool = value, true
		case intBits[typ] > 0:
			n, err := strconv.ParseInt(value, 10, intBits[typ])
			if err != nil {
				return nil, fmt.Errorf("where %q: %q is not an integer in the range of %s", where, value, typ)
			}
			c.Value = strconv.FormatInt(n, 10)
		default:
			return nil, fmt.Errorf("where %q: variable %q is %s; only bool and integer types are supported", where, name, typ)
		}
		conds = append(conds, c)
	}
	if len(conds) == 0 {
		return nil, fmt.Errorf("where is empty")
	}
	return conds, nil
}

// VectorDims 返回类型 vector(N) 的维数。N 是 1 到 16000（pgvector 的上限），括号里外都不能有空格。
func VectorDims(typ string) (dims int, ok bool) {
	s, ok := strings.CutPrefix(typ, "vector(")
	n, err := strconv.Atoi(strings.TrimSuffix(s, ")"))
	return n, ok && err == nil && n >= 1 && n <= 16000 && typ == fmt.Sprintf("vector(%d)", n)
}

var (
	firstCap = regexp.MustCompile(`(.)([A-Z][a-z]+)`)
	allCap   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
)

func SnakeCase(s string) string {
	if s == "" {
		return ""
	}

	s = firstCap.ReplaceAllString(s, `${1}_${2}`)
	s = allCap.ReplaceAllString(s, `${1}_${2}`)
	s = strings.ReplaceAll(s, "-", "_")

	return strings.ToLower(s)
}

func PascalCase(s string) string {
	if s == "" {
		return ""
	}

	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == '_' || r == '-' || r == ' '
	})

	var b strings.Builder

	for _, p := range parts {
		if p == "" {
			continue
		}

		b.WriteString(strings.ToUpper(p[:1]))
		b.WriteString(p[1:])
	}

	return b.String()
}

func LowerCamelCase(s string) string {
	p := PascalCase(s)
	if p == "" {
		return ""
	}

	return strings.ToLower(p[:1]) + p[1:]
}

func SplitTrimSpace(s string) []string {
	parts := strings.Split(s, ",")

	result := make([]string, 0, len(parts))

	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}

	return result
}

func FindBean(schema *Schema, name string) (*Bean, error) {
	for i := range schema.Beans {
		if schema.Beans[i].Name == name {
			return &schema.Beans[i], nil
		}
	}

	return nil, fmt.Errorf("bean %q not found", name)
}
