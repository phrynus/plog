package plogdb

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

// FieldType 是抽象的数据库列类型，由 Dialect 映射为具体数据库的 SQL 类型。
type FieldType string

const (
	TypeBigInt FieldType = "bigint"
	TypeInt    FieldType = "int"
	TypeString FieldType = "string"
	TypeText   FieldType = "text"
	TypeTime   FieldType = "time"
	TypeBool   FieldType = "bool"
	TypeJSON   FieldType = "json"
)

// ColumnDef 描述一个用于建表的列（由 Dialect 生成 DDL 时使用）。
type ColumnDef struct {
	// Name 列名（不含引号）。
	Name string
	// Type 抽象类型，SQLType 为空时由 Dialect 映射。
	Type FieldType
	// SQLType 直接指定 SQL 类型，非空时优先于 Type。
	SQLType string
	// NotNull 是否 NOT NULL。
	NotNull bool
}

// Dialect 描述一种数据库的 SQL 方言差异。
//
// 内置实现：MySQLDialect、PostgresDialect、SQLiteDialect、SQLServerDialect。
// 如需支持其他数据库，可实现本接口并通过 WithDialect 传入。
type Dialect interface {
	// Name 返回方言名称（如 "mysql"、"postgres"）。
	Name() string
	// Placeholder 返回第 n 个（从 1 开始）绑定参数占位符。
	Placeholder(n int) string
	// Quote 返回正确转义并引用后的标识符。
	Quote(ident string) string
	// ColumnType 返回抽象类型对应的 SQL 类型。
	ColumnType(t FieldType) string
	// CreateTableSQL 返回 table（可包含 schema，形如 schema.table）的建表语句。
	// columns 为需要创建的日志字段列；自增主键列由实现自动追加。
	CreateTableSQL(table string, columns []ColumnDef) string
}

// quoteQualifiedTable 按 "." 拆分 schema 与表名并逐段引用。
func quoteQualifiedTable(d Dialect, table string) string {
	parts := strings.Split(table, ".")
	for i, part := range parts {
		parts[i] = d.Quote(part)
	}
	return strings.Join(parts, ".")
}

// quoteAnsi 使用 ANSI 风格双引号引用标识符。
func quoteAnsi(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func quoteMySQL(ident string) string {
	return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
}

func quoteSQLServer(ident string) string {
	return "[" + strings.ReplaceAll(ident, "]", "]]") + "]"
}

func columnSQLType(d Dialect, c ColumnDef) string {
	if c.SQLType != "" {
		return c.SQLType
	}
	t := c.Type
	if t == "" {
		t = TypeText
	}
	return d.ColumnType(t)
}

// MySQLDialect 是 MySQL / MariaDB / TiDB 使用的方言。
type MySQLDialect struct{}

func (MySQLDialect) Name() string              { return "mysql" }
func (MySQLDialect) Placeholder(int) string    { return "?" }
func (MySQLDialect) Quote(ident string) string { return quoteMySQL(ident) }

func (MySQLDialect) ColumnType(t FieldType) string {
	switch t {
	case TypeBigInt:
		return "BIGINT"
	case TypeInt:
		return "INT"
	case TypeString:
		return "VARCHAR(255)"
	case TypeText:
		return "LONGTEXT"
	case TypeTime:
		return "DATETIME(3)"
	case TypeBool:
		return "TINYINT(1)"
	case TypeJSON:
		return "JSON"
	default:
		return "TEXT"
	}
}

func (d MySQLDialect) CreateTableSQL(table string, cols []ColumnDef) string {
	var b strings.Builder
	b.WriteString("CREATE TABLE IF NOT EXISTS ")
	b.WriteString(quoteQualifiedTable(d, table))
	b.WriteString(" (\n  ")
	b.WriteString(d.Quote("id"))
	b.WriteString(" BIGINT NOT NULL AUTO_INCREMENT")
	for _, c := range cols {
		b.WriteString(",\n  ")
		b.WriteString(d.Quote(c.Name))
		b.WriteByte(' ')
		b.WriteString(columnSQLType(d, c))
		if c.NotNull {
			b.WriteString(" NOT NULL")
		}
	}
	b.WriteString(",\n  PRIMARY KEY (")
	b.WriteString(d.Quote("id"))
	b.WriteString(")\n) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4")
	return b.String()
}

// PostgresDialect 是 PostgreSQL / pgx / lib/pq 使用的方言。
type PostgresDialect struct{}

func (PostgresDialect) Name() string              { return "postgres" }
func (PostgresDialect) Placeholder(n int) string  { return "$" + strconv.Itoa(n) }
func (PostgresDialect) Quote(ident string) string { return quoteAnsi(ident) }

func (PostgresDialect) ColumnType(t FieldType) string {
	switch t {
	case TypeBigInt:
		return "BIGINT"
	case TypeInt:
		return "INTEGER"
	case TypeString:
		return "VARCHAR(255)"
	case TypeText:
		return "TEXT"
	case TypeTime:
		return "TIMESTAMPTZ"
	case TypeBool:
		return "BOOLEAN"
	case TypeJSON:
		return "JSONB"
	default:
		return "TEXT"
	}
}

func (d PostgresDialect) CreateTableSQL(table string, cols []ColumnDef) string {
	var b strings.Builder
	b.WriteString("CREATE TABLE IF NOT EXISTS ")
	b.WriteString(quoteQualifiedTable(d, table))
	b.WriteString(" (\n  ")
	b.WriteString(d.Quote("id"))
	b.WriteString(" BIGSERIAL PRIMARY KEY")
	for _, c := range cols {
		b.WriteString(",\n  ")
		b.WriteString(d.Quote(c.Name))
		b.WriteByte(' ')
		b.WriteString(columnSQLType(d, c))
		if c.NotNull {
			b.WriteString(" NOT NULL")
		}
	}
	b.WriteString("\n)")
	return b.String()
}

// SQLiteDialect 是 SQLite 使用的方言。
type SQLiteDialect struct{}

func (SQLiteDialect) Name() string              { return "sqlite" }
func (SQLiteDialect) Placeholder(int) string    { return "?" }
func (SQLiteDialect) Quote(ident string) string { return quoteAnsi(ident) }

func (SQLiteDialect) ColumnType(t FieldType) string {
	switch t {
	case TypeBigInt, TypeInt, TypeBool:
		return "INTEGER"
	case TypeTime:
		return "DATETIME"
	case TypeString, TypeText, TypeJSON:
		return "TEXT"
	default:
		return "TEXT"
	}
}

func (d SQLiteDialect) CreateTableSQL(table string, cols []ColumnDef) string {
	var b strings.Builder
	b.WriteString("CREATE TABLE IF NOT EXISTS ")
	b.WriteString(quoteQualifiedTable(d, table))
	b.WriteString(" (\n  ")
	b.WriteString(d.Quote("id"))
	b.WriteString(" INTEGER PRIMARY KEY AUTOINCREMENT")
	for _, c := range cols {
		b.WriteString(",\n  ")
		b.WriteString(d.Quote(c.Name))
		b.WriteByte(' ')
		b.WriteString(columnSQLType(d, c))
		if c.NotNull {
			b.WriteString(" NOT NULL")
		}
	}
	b.WriteString("\n)")
	return b.String()
}

// SQLServerDialect 是 Microsoft SQL Server 使用的方言。
type SQLServerDialect struct{}

func (SQLServerDialect) Name() string              { return "sqlserver" }
func (SQLServerDialect) Placeholder(n int) string  { return "@p" + strconv.Itoa(n) }
func (SQLServerDialect) Quote(ident string) string { return quoteSQLServer(ident) }

func (SQLServerDialect) ColumnType(t FieldType) string {
	switch t {
	case TypeBigInt:
		return "BIGINT"
	case TypeInt:
		return "INT"
	case TypeString:
		return "NVARCHAR(255)"
	case TypeText:
		return "NVARCHAR(MAX)"
	case TypeTime:
		return "DATETIME2(3)"
	case TypeBool:
		return "BIT"
	case TypeJSON:
		return "NVARCHAR(MAX)"
	default:
		return "NVARCHAR(MAX)"
	}
}

func (d SQLServerDialect) CreateTableSQL(table string, cols []ColumnDef) string {
	var b strings.Builder
	quoted := quoteQualifiedTable(d, table)
	b.WriteString("IF OBJECT_ID(N'")
	b.WriteString(strings.ReplaceAll(quoted, "'", "''"))
	b.WriteString("', N'U') IS NULL\nBEGIN\n  CREATE TABLE ")
	b.WriteString(quoted)
	b.WriteString(" (\n    ")
	b.WriteString(d.Quote("id"))
	b.WriteString(" BIGINT IDENTITY(1,1) PRIMARY KEY")
	for _, c := range cols {
		b.WriteString(",\n    ")
		b.WriteString(d.Quote(c.Name))
		b.WriteByte(' ')
		b.WriteString(columnSQLType(d, c))
		if c.NotNull {
			b.WriteString(" NOT NULL")
		}
	}
	b.WriteString("\n  )\nEND")
	return b.String()
}

// DialectByName 按名称返回内置方言，名称大小写不敏感。
// 支持别名：mysql/mariadb/tidb、postgres/postgresql/pgx/pq、
// sqlite/sqlite3、sqlserver/mssql。
func DialectByName(name string) (Dialect, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "mysql", "mariadb", "tidb":
		return MySQLDialect{}, nil
	case "postgres", "postgresql", "pgx", "pq":
		return PostgresDialect{}, nil
	case "sqlite", "sqlite3":
		return SQLiteDialect{}, nil
	case "sqlserver", "mssql":
		return SQLServerDialect{}, nil
	default:
		return nil, fmt.Errorf("plogdb: 未知数据库方言 %q", name)
	}
}

// driverTypeInfo 返回底层驱动类型的完整名称（小写），用于方言自动识别。
func driverTypeInfo(d any) string {
	t := reflect.TypeOf(d)
	if t == nil {
		return ""
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return strings.ToLower(t.PkgPath() + "." + t.Name())
}
