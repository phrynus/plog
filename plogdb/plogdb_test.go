package plogdb_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/phrynus/plog"
	plogdb "github.com/phrynus/plog/plogdb"
)

// ──────────────────────────── fake database driver ────────────────────────────

type execRecord struct {
	query string
	args  []any
}

type fakeState struct {
	mu       sync.Mutex
	execs    []execRecord
	failNext int
}

func (s *fakeState) exec(query string, args []driver.NamedValue) (driver.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	vals := make([]any, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	s.execs = append(s.execs, execRecord{query: query, args: vals})

	if s.failNext > 0 {
		s.failNext--
		return nil, errors.New("fake db failure")
	}
	return driver.RowsAffected(0), nil
}

func (s *fakeState) snapshot() []execRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]execRecord, len(s.execs))
	copy(out, s.execs)
	return out
}

func (s *fakeState) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.execs = nil
}

func (s *fakeState) failNextN(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failNext = n
}

type fakeDriver struct {
	state *fakeState
}

func (d *fakeDriver) Open(string) (driver.Conn, error) {
	return &fakeConn{state: d.state}, nil
}

type fakeConn struct {
	state *fakeState
}

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}
func (c *fakeConn) Close() error              { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) { return nil, errors.New("not implemented") }

func (c *fakeConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.state.exec(query, args)
}

// 用于方言自动识别测试驱动类型名包含对应关键字。
type fakeMySQLDriver struct{ *fakeDriver }
type fakePgxDriver struct{ *fakeDriver }
type fakeSQLiteDriver struct{ *fakeDriver }
type fakeMSSQLDriver struct{ *fakeDriver }

var driverSeq atomic.Int64

func openWithDriver(t *testing.T, drv driver.Driver) *sql.DB {
	t.Helper()
	name := fmt.Sprintf("plogdb-test-%d", driverSeq.Add(1))
	sql.Register(name, drv)
	db, err := sql.Open(name, "dsn")
	if err != nil {
		t.Fatalf("sql.Open 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openFakeDB(t *testing.T, state *fakeState) *sql.DB {
	return openWithDriver(t, &fakeDriver{state: state})
}

// ──────────────────────────── dialect tests ────────────────────────────

func TestDialectSQL(t *testing.T) {
	cols := []plogdb.ColumnDef{
		{Name: "created_at", Type: plogdb.TypeTime, NotNull: true},
		{Name: "level", Type: plogdb.TypeString, NotNull: true},
		{Name: "message", Type: plogdb.TypeText, NotNull: true},
		{Name: "line", Type: plogdb.TypeInt},
		{Name: "payload", Type: plogdb.TypeJSON},
	}

	tests := []struct {
		name         string
		dialect      plogdb.Dialect
		placeholders []string
		quote        string
		ddlContains  []string
	}{
		{
			name:         "mysql",
			dialect:      plogdb.MySQLDialect{},
			placeholders: []string{"?", "?"},
			quote:        "`a`",
			ddlContains: []string{
				"CREATE TABLE IF NOT EXISTS `plog`",
				"`id` BIGINT NOT NULL AUTO_INCREMENT",
				"`created_at` DATETIME(3) NOT NULL",
				"`payload` JSON",
				"ENGINE=InnoDB",
			},
		},
		{
			name:         "postgres",
			dialect:      plogdb.PostgresDialect{},
			placeholders: []string{"$1", "$2"},
			quote:        `"a"`,
			ddlContains: []string{
				`CREATE TABLE IF NOT EXISTS "plog"`,
				`"id" BIGSERIAL PRIMARY KEY`,
				`"created_at" TIMESTAMPTZ NOT NULL`,
				`"message" TEXT NOT NULL`,
				`"payload" JSONB`,
			},
		},
		{
			name:         "sqlite",
			dialect:      plogdb.SQLiteDialect{},
			placeholders: []string{"?", "?"},
			quote:        `"a"`,
			ddlContains: []string{
				`CREATE TABLE IF NOT EXISTS "plog"`,
				`"id" INTEGER PRIMARY KEY AUTOINCREMENT`,
				`"created_at" DATETIME NOT NULL`,
				`"payload" TEXT`,
				`"line" INTEGER`,
			},
		},
		{
			name:         "sqlserver",
			dialect:      plogdb.SQLServerDialect{},
			placeholders: []string{"@p1", "@p2"},
			quote:        "[a]",
			ddlContains: []string{
				"IF OBJECT_ID(N'[plog]', N'U') IS NULL",
				"[id] BIGINT IDENTITY(1,1) PRIMARY KEY",
				"[created_at] DATETIME2(3) NOT NULL",
				"[message] NVARCHAR(MAX) NOT NULL",
				"[payload] NVARCHAR(MAX)",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.dialect.Name(); got != tt.name {
				t.Fatalf("Name() = %q, 期望 %q", got, tt.name)
			}
			for i, want := range tt.placeholders {
				if got := tt.dialect.Placeholder(i + 1); got != want {
					t.Fatalf("Placeholder(%d) = %q, 期望 %q", i+1, got, want)
				}
			}
			if got := tt.dialect.Quote("a"); got != tt.quote {
				t.Fatalf("Quote(a) = %q, 期望 %q", got, tt.quote)
			}
			ddl := tt.dialect.CreateTableSQL("plog", cols)
			for _, want := range tt.ddlContains {
				if !strings.Contains(ddl, want) {
					t.Fatalf("建表语句缺少 %q:\n%s", want, ddl)
				}
			}
		})
	}
}

func TestDialectQuoteEscapes(t *testing.T) {
	if got := (plogdb.MySQLDialect{}).Quote("a`b"); got != "`a``b`" {
		t.Fatalf("MySQL 引用转义错误: %q", got)
	}
	if got := (plogdb.PostgresDialect{}).Quote(`a"b`); got != `"a""b"` {
		t.Fatalf("Postgres 引用转义错误: %q", got)
	}
	if got := (plogdb.SQLServerDialect{}).Quote("a]b"); got != "[a]]b]" {
		t.Fatalf("SQLServer 引用转义错误: %q", got)
	}
}

func TestDialectByName(t *testing.T) {
	cases := map[string]string{
		"mysql":      "mysql",
		"mariadb":    "mysql",
		"postgres":   "postgres",
		"PostgreSQL": "postgres",
		"pgx":        "postgres",
		"sqlite":     "sqlite",
		"sqlite3":    "sqlite",
		"sqlserver":  "sqlserver",
		"mssql":      "sqlserver",
	}
	for name, want := range cases {
		d, err := plogdb.DialectByName(name)
		if err != nil {
			t.Fatalf("DialectByName(%q) 失败: %v", name, err)
		}
		if d.Name() != want {
			t.Fatalf("DialectByName(%q) = %s, 期望 %s", name, d.Name(), want)
		}
	}
	if _, err := plogdb.DialectByName("unknown"); err == nil {
		t.Fatal("未知方言应返回错误")
	}
}

func TestDetectDialect(t *testing.T) {
	cases := []struct {
		name string
		drv  driver.Driver
		want string
	}{
		{"mysql", &fakeMySQLDriver{&fakeDriver{state: &fakeState{}}}, "mysql"},
		{"pgx", &fakePgxDriver{&fakeDriver{state: &fakeState{}}}, "postgres"},
		{"sqlite", &fakeSQLiteDriver{&fakeDriver{state: &fakeState{}}}, "sqlite"},
		{"mssql", &fakeMSSQLDriver{&fakeDriver{state: &fakeState{}}}, "sqlserver"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			db := openWithDriver(t, tt.drv)
			d, err := plogdb.DetectDialect(db)
			if err != nil {
				t.Fatalf("DetectDialect 失败: %v", err)
			}
			if d.Name() != tt.want {
				t.Fatalf("识别为 %s, 期望 %s", d.Name(), tt.want)
			}
		})
	}

	db := openFakeDB(t, &fakeState{})
	if _, err := plogdb.DetectDialect(db); err == nil {
		t.Fatal("未知驱动应返回错误")
	}
}

// ──────────────────────────── writer tests ────────────────────────────

func TestWriterInsertBatch(t *testing.T) {
	state := &fakeState{}
	db := openFakeDB(t, state)

	w, err := plogdb.New(db,
		plogdb.WithDialect(plogdb.SQLiteDialect{}),
		plogdb.WithTable("logs"),
		plogdb.WithBatchSize(2),
		plogdb.WithFlushInterval(time.Hour),
	)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}

	execs := state.snapshot()
	if len(execs) != 1 || !strings.Contains(execs[0].query, `CREATE TABLE IF NOT EXISTS "logs"`) {
		t.Fatalf("期望自动建表，实际执行: %+v", execs)
	}
	state.reset()

	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	recs := []plog.Record{
		{Time: t0, Level: plog.LevelInfo, Tag: "MAIN", Message: "m1", File: "main.go", Line: 10},
		{Time: t0.Add(time.Second), Level: plog.LevelWarn, Tag: "MAIN", Message: "m2", File: "main.go", Line: 11},
		{Time: t0.Add(2 * time.Second), Level: plog.LevelError, Tag: "SUB", Message: "m3"},
	}
	for _, rec := range recs {
		if err := w.Write(rec); err != nil {
			t.Fatalf("Write 失败: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	execs = state.snapshot()
	if len(execs) != 2 {
		t.Fatalf("期望 2 次批量插入，实际 %d 次", len(execs))
	}

	insert1 := execs[0]
	wantQuery := `INSERT INTO "logs" ("created_at", "level", "tag", "message", "file", "line") VALUES (?, ?, ?, ?, ?, ?), (?, ?, ?, ?, ?, ?)`
	if insert1.query != wantQuery {
		t.Fatalf("INSERT SQL 不匹配:\n得到: %s\n期望: %s", insert1.query, wantQuery)
	}
	if len(insert1.args) != 12 {
		t.Fatalf("第一组参数数量 = %d, 期望 12", len(insert1.args))
	}
	gotTime, ok := insert1.args[0].(time.Time)
	if !ok || !gotTime.Equal(t0) {
		t.Fatalf("第一行时间 = %v, 期望 %v", insert1.args[0], t0)
	}
	wantArgs := []any{"INFO", "MAIN", "m1", "main.go", int64(10)}
	for i, want := range wantArgs {
		if got := insert1.args[i+1]; got != want {
			t.Fatalf("第一行第 %d 个参数 = %v (%T), 期望 %v (%T)", i+1, got, got, want, want)
		}
	}

	insert2 := execs[1]
	if len(insert2.args) != 6 {
		t.Fatalf("第二组参数数量 = %d, 期望 6", len(insert2.args))
	}
	if insert2.args[1] != "ERROR" || insert2.args[2] != "SUB" || insert2.args[3] != "m3" {
		t.Fatalf("第二组数据不匹配: %v", insert2.args)
	}
}

func TestWriterCustomColumnsAndFields(t *testing.T) {
	state := &fakeState{}
	db := openFakeDB(t, state)

	w, err := plogdb.New(db,
		plogdb.WithDialect(plogdb.PostgresDialect{}),
		plogdb.WithTable("audit.logs"),
		plogdb.WithColumns(plogdb.Columns{
			Time:    "ts",
			Level:   "-",
			Tag:     "source",
			Message: "msg",
			File:    "-",
			Line:    "-",
		}),
		plogdb.WithFields(
			plogdb.Field{Name: "user_id", Type: plogdb.TypeBigInt, Value: plogdb.FromFields("uid")},
			plogdb.Field{Name: "kind", Type: plogdb.TypeString, Value: func(plog.Record) any { return "audit" }},
			plogdb.Field{Name: "trace_id", Type: plogdb.TypeString},
		),
	)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}

	execs := state.snapshot()
	if len(execs) != 1 {
		t.Fatalf("期望 1 次建表，实际 %d 次", len(execs))
	}
	ddl := execs[0].query
	for _, want := range []string{
		`CREATE TABLE IF NOT EXISTS "audit"."logs"`,
		`"ts" TIMESTAMPTZ NOT NULL`,
		`"source" VARCHAR(255) NOT NULL`,
		`"msg" TEXT NOT NULL`,
		`"user_id" BIGINT`,
		`"kind" VARCHAR(255)`,
		`"trace_id" VARCHAR(255)`,
	} {
		if !strings.Contains(ddl, want) {
			t.Fatalf("建表语句缺少 %q:\n%s", want, ddl)
		}
	}
	for _, disabled := range []string{`"level"`, `"file"`, `"line"`, `"created_at"`, `"tag"`, `"message"`} {
		if strings.Contains(ddl, disabled) {
			t.Fatalf("建表语句不应包含被禁用的列 %q:\n%s", disabled, ddl)
		}
	}
	state.reset()

	t0 := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	rec := plog.Record{
		Time:    t0,
		Level:   plog.LevelWarn,
		Tag:     "TX",
		Message: "paid",
		File:    "ignored.go",
		Line:    99,
		Fields:  map[string]any{"uid": 7, "trace_id": "t-1", "unused": "x"},
	}
	if err := w.Write(rec); err != nil {
		t.Fatalf("Write 失败: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	execs = state.snapshot()
	if len(execs) != 1 {
		t.Fatalf("期望 1 次插入，实际 %d 次", len(execs))
	}
	wantQuery := `INSERT INTO "audit"."logs" ("ts", "source", "msg", "user_id", "kind", "trace_id") VALUES ($1, $2, $3, $4, $5, $6)`
	if execs[0].query != wantQuery {
		t.Fatalf("INSERT SQL 不匹配:\n得到: %s\n期望: %s", execs[0].query, wantQuery)
	}
	wantArgs := []any{t0, "TX", "paid", int64(7), "audit", "t-1"}
	if len(execs[0].args) != len(wantArgs) {
		t.Fatalf("参数数量 = %d, 期望 %d", len(execs[0].args), len(wantArgs))
	}
	for i, want := range wantArgs {
		got := execs[0].args[i]
		if wt, ok := want.(time.Time); ok {
			gt, ok := got.(time.Time)
			if !ok || !gt.Equal(wt) {
				t.Fatalf("参数[%d] = %v, 期望 %v", i, got, wt)
			}
			continue
		}
		if got != want {
			t.Fatalf("参数[%d] = %v (%T), 期望 %v (%T)", i, got, got, want, want)
		}
	}
}

func TestWriterCloseRetryAndErrors(t *testing.T) {
	state := &fakeState{}
	db := openFakeDB(t, state)

	var errs []error
	var errMu sync.Mutex

	w, err := plogdb.New(db,
		plogdb.WithDialect(plogdb.MySQLDialect{}),
		plogdb.WithAutoMigrate(false),
		plogdb.WithBatchSize(1),
		plogdb.WithFlushInterval(time.Hour),
		plogdb.WithRetry(2, time.Millisecond),
		plogdb.WithOnError(func(err error) {
			errMu.Lock()
			errs = append(errs, err)
			errMu.Unlock()
		}),
	)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}

	state.failNextN(1)
	if err := w.Write(plog.Record{Time: time.Now(), Level: plog.LevelInfo, Message: "retry-me"}); err != nil {
		t.Fatalf("Write 失败: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("重试成功时 Close 不应返回错误: %v", err)
	}

	execs := state.snapshot()
	if len(execs) != 2 {
		t.Fatalf("期望首次失败后重试成功，共 2 次执行，实际 %d 次", len(execs))
	}
	errMu.Lock()
	if len(errs) != 0 {
		t.Fatalf("重试成功时不应触发 OnError，实际: %v", errs)
	}
	errMu.Unlock()

	if err := w.Write(plog.Record{Message: "late"}); !errors.Is(err, plogdb.ErrClosed) {
		t.Fatalf("关闭后写入应返回 ErrClosed，实际: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("重复 Close 应安全返回 nil，实际: %v", err)
	}
}

func TestWriterReportsErrorOnClose(t *testing.T) {
	state := &fakeState{}
	db := openFakeDB(t, state)

	errCh := make(chan error, 1)
	w, err := plogdb.New(db,
		plogdb.WithDialect(plogdb.SQLiteDialect{}),
		plogdb.WithAutoMigrate(false),
		plogdb.WithBatchSize(1),
		plogdb.WithFlushInterval(time.Hour),
		plogdb.WithOnError(func(err error) {
			select {
			case errCh <- err:
			default:
			}
		}),
	)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}

	state.failNextN(1)
	if err := w.Write(plog.Record{Time: time.Now(), Level: plog.LevelError, Message: "boom"}); err != nil {
		t.Fatalf("Write 失败: %v", err)
	}
	closeErr := w.Close()
	if closeErr == nil {
		t.Fatal("写入失败时 Close 应返回最后一个错误")
	}
	select {
	case got := <-errCh:
		if !strings.Contains(got.Error(), "fake db failure") {
			t.Fatalf("OnError 收到错误 = %v", got)
		}
	default:
		t.Fatal("写入失败时应触发 OnError")
	}
}

func TestWriterSyncModeAndFilter(t *testing.T) {
	state := &fakeState{}
	db := openFakeDB(t, state)

	w, err := plogdb.New(db,
		plogdb.WithDialect(plogdb.SQLiteDialect{}),
		plogdb.WithAutoMigrate(false),
		plogdb.WithSyncMode(true),
		plogdb.WithFilter(func(rec plog.Record) bool {
			return rec.Level >= plog.LevelWarn
		}),
	)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}

	if err := w.Write(plog.Record{Time: time.Now(), Level: plog.LevelDebug, Message: "filtered"}); err != nil {
		t.Fatalf("被过滤记录不应报错: %v", err)
	}
	if got := len(state.snapshot()); got != 0 {
		t.Fatalf("被过滤记录不应写库，实际执行 %d 次", got)
	}

	if err := w.Write(plog.Record{Time: time.Now(), Level: plog.LevelError, Message: "sync-error"}); err != nil {
		t.Fatalf("同步写入失败: %v", err)
	}
	execs := state.snapshot()
	if len(execs) != 1 {
		t.Fatalf("同步模式应立即写入，实际 %d 次", len(execs))
	}
	if execs[0].args[1] != "ERROR" || execs[0].args[3] != "sync-error" {
		t.Fatalf("同步写入参数不匹配: %v", execs[0].args)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	if err := w.Write(plog.Record{Level: plog.LevelError, Message: "late"}); !errors.Is(err, plogdb.ErrClosed) {
		t.Fatalf("同步模式关闭后写入应返回 ErrClosed，实际: %v", err)
	}
}

func TestAttachWithPlog(t *testing.T) {
	state := &fakeState{}
	db := openFakeDB(t, state)

	l, err := plog.New(plog.Config{
		Filename:    filepath.Join(t.TempDir(), "app.log"),
		StdoutLevel: plog.LevelNone,
		BufferSize:  64,
	})
	if err != nil {
		t.Fatalf("plog.New 失败: %v", err)
	}

	_, err = plogdb.Attach(l, db,
		plogdb.WithDialect(plogdb.SQLiteDialect{}),
		plogdb.WithTable("app_log"),
		plogdb.WithBatchSize(10),
		plogdb.WithFlushInterval(time.Hour),
		plogdb.WithField(plogdb.Field{
			Name:  "order_id",
			Type:  plogdb.TypeBigInt,
			Value: plogdb.FromFields("order_id"),
		}),
	)
	if err != nil {
		t.Fatalf("plogdb.Attach 失败: %v", err)
	}

	l.WithFields(map[string]any{"order_id": 123}).Info("订单创建")
	if err := l.Close(); err != nil {
		t.Fatalf("plog.Log.Close 失败: %v", err)
	}

	execs := state.snapshot()
	if len(execs) != 2 {
		t.Fatalf("期望建表 + 插入共 2 次执行，实际 %d 次: %+v", len(execs), execs)
	}
	if !strings.Contains(execs[0].query, `CREATE TABLE IF NOT EXISTS "app_log"`) {
		t.Fatalf("未自动建表: %s", execs[0].query)
	}
	insert := execs[1]
	if !strings.HasPrefix(insert.query, `INSERT INTO "app_log" (`) {
		t.Fatalf("插入 SQL 异常: %s", insert.query)
	}
	if len(insert.args) != 7 {
		t.Fatalf("参数数量 = %d, 期望 7（6 个内置列 + order_id）", len(insert.args))
	}
	if _, ok := insert.args[0].(time.Time); !ok {
		t.Fatalf("参数[0] 应为时间，实际 %T", insert.args[0])
	}
	if insert.args[1] != "INFO" || insert.args[2] != "MAIN" || insert.args[3] != "订单创建" {
		t.Fatalf("内置列参数不匹配: %v", insert.args)
	}
	if insert.args[6] != int64(123) {
		t.Fatalf("order_id = %v (%T), 期望 123", insert.args[6], insert.args[6])
	}
}

func TestNewValidation(t *testing.T) {
	if _, err := plogdb.New(nil); err == nil {
		t.Fatal("db 为 nil 应返回错误")
	}

	db := openFakeDB(t, &fakeState{})
	if _, err := plogdb.New(db,
		plogdb.WithDialect(plogdb.SQLiteDialect{}),
		plogdb.WithAutoMigrate(false),
		plogdb.WithColumns(plogdb.Columns{Level: "-", Tag: "-", Message: "-", File: "-", Line: "-", Time: "-"}),
	); err == nil {
		t.Fatal("禁用所有内置列且没有自定义列时应返回错误")
	}

	if _, err := plogdb.New(db,
		plogdb.WithDialect(plogdb.SQLiteDialect{}),
		plogdb.WithAutoMigrate(false),
		plogdb.WithField(plogdb.Field{}),
	); err == nil {
		t.Fatal("自定义字段缺少列名应返回错误")
	}

	if _, err := plogdb.New(db,
		plogdb.WithDialect(plogdb.SQLiteDialect{}),
		plogdb.WithAutoMigrate(false),
		plogdb.WithColumns(plogdb.Columns{Message: "dup"}),
		plogdb.WithField(plogdb.Field{Name: "DUP"}),
	); err == nil {
		t.Fatal("重复列名应返回错误")
	}
}
