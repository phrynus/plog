// Package plogdb 提供把 plog 日志记录持久化到数据库的 Sink 实现。
//
// 本包只依赖标准库 database/sql 与 plog 核心，不绑定任何具体数据库驱动：
// 使用者自行传入 *sql.DB，因此可与 MySQL、PostgreSQL、SQLite、SQL Server
// 等任意 database/sql 兼容驱动配合使用。
//
// 内置四种方言：MySQLDialect、PostgresDialect、SQLiteDialect、SQLServerDialect。
// 未指定方言时会根据 *sql.DB 的底层驱动类型自动识别；也可以实现 Dialect
// 接口并通过 WithDialect 传入自定义方言。
//
// 基本用法：
//
//	w, err := plogdb.New(db, plogdb.WithTable("sys_log"))
//	if err != nil {
//		return err
//	}
//	l.AddSink(w) // plog 关闭时会自动 Close 该 Writer 并刷新缓冲
package plogdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/phrynus/plog"
)

// ErrClosed 在 Writer 已关闭后继续写入时返回。
var ErrClosed = errors.New("plogdb: writer closed")

// 默认表名与内置字段列名。
const (
	DefaultTable         = "plog"
	DefaultTimeColumn    = "created_at"
	DefaultLevelColumn   = "level"
	DefaultTagColumn     = "tag"
	DefaultMessageColumn = "message"
	DefaultFileColumn    = "file"
	DefaultLineColumn    = "line"
)

// Columns 配置内置日志字段映射到数据库表的列名。
//
// 零值或空字符串表示使用默认列名；设置为 "-" 表示不写入该字段
// （适用于已有日志表没有对应列的场景）。
type Columns struct {
	Time    string
	Level   string
	Tag     string
	Message string
	File    string
	Line    string
}

// Field 描述一个额外的自定义日志列。
type Field struct {
	// Name 数据库列名（必填）。
	Name string
	// Type 抽象类型，用于自动建表；为空时使用 TypeText。
	Type FieldType
	// SQLType 直接指定 SQL 类型，非空时优先于 Type。
	SQLType string
	// Value 从日志记录中提取列值；为 nil 时从 rec.Fields[Name] 读取。
	// 返回值需可被 database/sql 转换为驱动参数（如 string/int64/time.Time/bool/nil）。
	Value func(rec plog.Record) any
}

// FromFields 返回一个从 rec.Fields[key] 取值的提取函数，
// 便于把 plog.WithFields 传入的结构化字段映射到自定义列。
func FromFields(key string) func(rec plog.Record) any {
	return func(rec plog.Record) any {
		if rec.Fields == nil {
			return nil
		}
		return rec.Fields[key]
	}
}

// Option 用于配置 Writer。
type Option func(*options)

type options struct {
	table         string
	dialect       Dialect
	columns       Columns
	extra         []Field
	autoMigrate   bool
	batchSize     int
	flushInterval time.Duration
	bufferSize    int
	blockOnFull   bool
	syncMode      bool
	writeTimeout  time.Duration
	retryAttempts int
	retryDelay    time.Duration
	onError       func(error)
	filter        func(plog.Record) bool
}

func defaultOptions() options {
	return options{
		table:         DefaultTable,
		autoMigrate:   true,
		batchSize:     100,
		flushInterval: time.Second,
		bufferSize:    1024,
		writeTimeout:  10 * time.Second,
		retryAttempts: 1,
		retryDelay:    200 * time.Millisecond,
	}
}

func mergeColumns(dst *Columns, src Columns) {
	if src.Time != "" {
		dst.Time = src.Time
	}
	if src.Level != "" {
		dst.Level = src.Level
	}
	if src.Tag != "" {
		dst.Tag = src.Tag
	}
	if src.Message != "" {
		dst.Message = src.Message
	}
	if src.File != "" {
		dst.File = src.File
	}
	if src.Line != "" {
		dst.Line = src.Line
	}
}

// WithTable 设置日志表名，可包含 schema（如 "logs.plog"），默认 "plog"。
func WithTable(table string) Option {
	return func(o *options) {
		if table != "" {
			o.table = table
		}
	}
}

// WithDialect 显式指定数据库方言。不指定时根据 *sql.DB 底层驱动自动识别。
func WithDialect(d Dialect) Option {
	return func(o *options) {
		if d != nil {
			o.dialect = d
		}
	}
}

// WithColumns 自定义内置字段对应的列名；空字符串沿用默认值，"-" 表示不写入该字段。
// 可多次调用，未指定的字段保持之前的值。
func WithColumns(c Columns) Option {
	return func(o *options) { mergeColumns(&o.columns, c) }
}

// WithField 追加一个自定义列。
func WithField(f Field) Option {
	return func(o *options) { o.extra = append(o.extra, f) }
}

// WithFields 追加多个自定义列。
func WithFields(fields ...Field) Option {
	return func(o *options) { o.extra = append(o.extra, fields...) }
}

// WithAutoMigrate 设置创建 Writer 时是否自动执行建表语句，默认 true。
func WithAutoMigrate(v bool) Option {
	return func(o *options) { o.autoMigrate = v }
}

// WithBatchSize 设置每组批量插入的行数，默认 100。
// 设置为 1 时逐条插入，可兼容不支持多行 VALUES 的数据库。
func WithBatchSize(n int) Option {
	return func(o *options) {
		if n > 0 {
			o.batchSize = n
		}
	}
}

// WithFlushInterval 设置后台批量写入的最大等待时间，默认 1s。
func WithFlushInterval(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.flushInterval = d
		}
	}
}

// WithBufferSize 设置异步队列容量，默认 1024。
func WithBufferSize(n int) Option {
	return func(o *options) {
		if n > 0 {
			o.bufferSize = n
		}
	}
}

// WithBlockOnFull 设置队列满时是否阻塞等待，默认 false（丢弃并计入 Dropped）。
func WithBlockOnFull(v bool) Option {
	return func(o *options) { o.blockOnFull = v }
}

// WithSyncMode 设置是否同步直接写入数据库（不经过后台队列与批量合并），默认 false。
func WithSyncMode(v bool) Option {
	return func(o *options) { o.syncMode = v }
}

// WithWriteTimeout 设置单次写入的超时时间，默认 10s；<=0 表示不限制。
func WithWriteTimeout(d time.Duration) Option {
	return func(o *options) { o.writeTimeout = d }
}

// WithRetry 设置写入失败时的总尝试次数与重试间隔，默认 1 次（不重试）。
func WithRetry(attempts int, delay time.Duration) Option {
	return func(o *options) {
		if attempts > 0 {
			o.retryAttempts = attempts
		}
		if delay >= 0 {
			o.retryDelay = delay
		}
	}
}

// WithOnError 设置写入错误回调，默认输出到 stderr。
// 回调在后台协程中执行，应避免阻塞。
func WithOnError(fn func(error)) Option {
	return func(o *options) { o.onError = fn }
}

// WithFilter 设置记录过滤函数，返回 false 的记录不会写入数据库。
func WithFilter(fn func(plog.Record) bool) Option {
	return func(o *options) { o.filter = fn }
}

// DetectDialect 根据 *sql.DB 的底层驱动类型自动识别内置方言。
// 无法识别时返回错误，此时请通过 WithDialect 显式指定。
func DetectDialect(db *sql.DB) (Dialect, error) {
	if db == nil {
		return nil, errors.New("plogdb: db 不能为空")
	}
	info := driverTypeInfo(db.Driver())
	switch {
	case strings.Contains(info, "mysql"), strings.Contains(info, "mariadb"), strings.Contains(info, "tidb"):
		return MySQLDialect{}, nil
	case strings.Contains(info, "pgx"), strings.Contains(info, "postgres"), strings.Contains(info, "lib/pq"):
		return PostgresDialect{}, nil
	case strings.Contains(info, "sqlite"):
		return SQLiteDialect{}, nil
	case strings.Contains(info, "mssql"), strings.Contains(info, "sqlserver"):
		return SQLServerDialect{}, nil
	default:
		return nil, fmt.Errorf("plogdb: 无法自动识别数据库方言（驱动 %s），请使用 WithDialect 显式指定", info)
	}
}

// column 是解析后的运行时列定义。
type column struct {
	name    string
	typ     FieldType
	sqlType string
	notNull bool
	value   func(plog.Record) any
}

func resolveColumns(cfg Columns, extras []Field) ([]column, error) {
	cols := make([]column, 0, 6+len(extras))

	addBuiltin := func(name, def string, typ FieldType, val func(plog.Record) any) {
		if name == "" {
			name = def
		}
		if name == "-" {
			return
		}
		cols = append(cols, column{name: name, typ: typ, notNull: true, value: val})
	}

	addBuiltin(cfg.Time, DefaultTimeColumn, TypeTime, func(r plog.Record) any { return r.Time })
	addBuiltin(cfg.Level, DefaultLevelColumn, TypeString, func(r plog.Record) any { return r.Level.String() })
	addBuiltin(cfg.Tag, DefaultTagColumn, TypeString, func(r plog.Record) any { return r.Tag })
	addBuiltin(cfg.Message, DefaultMessageColumn, TypeText, func(r plog.Record) any { return r.Message })
	addBuiltin(cfg.File, DefaultFileColumn, TypeString, func(r plog.Record) any { return r.File })
	addBuiltin(cfg.Line, DefaultLineColumn, TypeInt, func(r plog.Record) any { return r.Line })

	for _, f := range extras {
		if f.Name == "" {
			return nil, errors.New("plogdb: 自定义字段缺少列名 Field.Name")
		}
		if f.Name == "-" {
			continue
		}
		typ := f.Type
		if typ == "" {
			typ = TypeText
		}
		val := f.Value
		if val == nil {
			name := f.Name
			val = func(r plog.Record) any {
				if r.Fields == nil {
					return nil
				}
				return r.Fields[name]
			}
		}
		cols = append(cols, column{name: f.Name, typ: typ, sqlType: f.SQLType, value: val})
	}

	if len(cols) == 0 {
		return nil, errors.New("plogdb: 至少需要一个日志列")
	}

	seen := make(map[string]string, len(cols))
	for _, c := range cols {
		key := strings.ToLower(c.name)
		if prev, ok := seen[key]; ok {
			return nil, fmt.Errorf("plogdb: 列名 %q 与 %q 重复", c.name, prev)
		}
		seen[key] = c.name
	}
	return cols, nil
}

// Writer 是一个把 plog 记录批量写入数据库的 plog.Sink。
//
// 通过 New 创建，使用 AddSink 挂载到 plog.Log；关闭日志器时会自动 Close
// Writer 并刷新剩余记录。Writer 不会关闭传入的 *sql.DB（由调用方管理）。
type Writer struct {
	db      *sql.DB
	dialect Dialect
	table   string

	columns       []column
	quotedTable   string
	quotedColumns []string
	ddl           string

	autoMigrate   bool
	batchSize     int
	flushInterval time.Duration
	blockOnFull   bool
	syncMode      bool
	writeTimeout  time.Duration
	retryAttempts int
	retryDelay    time.Duration
	onError       func(error)
	filter        func(plog.Record) bool

	mu     sync.RWMutex
	closed bool
	ch     chan plog.Record
	done   chan struct{}

	dropped atomic.Uint64

	errMu   sync.Mutex
	lastErr error
}

var _ plog.Sink = (*Writer)(nil)

// New 创建数据库日志 Writer。
//
// 默认会自动执行建表语句（WithAutoMigrate(false) 可关闭）；
// 默认按方言自动识别（WithDialect 可显式指定）。
func New(db *sql.DB, opts ...Option) (*Writer, error) {
	if db == nil {
		return nil, errors.New("plogdb: db 不能为空")
	}

	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	if o.dialect == nil {
		d, err := DetectDialect(db)
		if err != nil {
			return nil, err
		}
		o.dialect = d
	}

	cols, err := resolveColumns(o.columns, o.extra)
	if err != nil {
		return nil, err
	}

	w := &Writer{
		db:            db,
		dialect:       o.dialect,
		table:         o.table,
		columns:       cols,
		autoMigrate:   o.autoMigrate,
		batchSize:     o.batchSize,
		flushInterval: o.flushInterval,
		blockOnFull:   o.blockOnFull,
		syncMode:      o.syncMode,
		writeTimeout:  o.writeTimeout,
		retryAttempts: o.retryAttempts,
		retryDelay:    o.retryDelay,
		onError:       o.onError,
		filter:        o.filter,
	}
	if w.onError == nil {
		w.onError = func(err error) {
			fmt.Fprintf(os.Stderr, "plogdb: %v\n", err)
		}
	}

	w.quotedTable = quoteQualifiedTable(w.dialect, w.table)
	w.quotedColumns = make([]string, len(cols))
	defs := make([]ColumnDef, len(cols))
	for i, c := range cols {
		w.quotedColumns[i] = w.dialect.Quote(c.name)
		defs[i] = ColumnDef{Name: c.name, Type: c.typ, SQLType: c.sqlType, NotNull: c.notNull}
	}
	w.ddl = w.dialect.CreateTableSQL(w.table, defs)

	if w.autoMigrate {
		ctx, cancel := w.writeContext()
		_, err := w.db.ExecContext(ctx, w.ddl)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("plogdb: 自动建表失败: %w", err)
		}
	}

	if !w.syncMode {
		w.ch = make(chan plog.Record, o.bufferSize)
		w.done = make(chan struct{})
		go w.run()
	}
	return w, nil
}

// Attach 创建 Writer 并挂载到日志器 l，等价于 New 后调用 l.AddSink(w)。
// 返回的 Writer 无需单独 Close，l.Close 会自动刷新并关闭它。
func Attach(l *plog.Log, db *sql.DB, opts ...Option) (*Writer, error) {
	w, err := New(db, opts...)
	if err != nil {
		return nil, err
	}
	l.AddSink(w)
	return w, nil
}

// Write 实现 plog.Sink，将一条记录加入写入队列。
// 队列满时默认立即丢弃并增加 Dropped 计数；启用 WithBlockOnFull 后则阻塞等待。
func (w *Writer) Write(rec plog.Record) error {
	if w.filter != nil && !w.filter(rec) {
		return nil
	}

	if w.syncMode {
		w.mu.RLock()
		if w.closed {
			w.mu.RUnlock()
			return ErrClosed
		}
		err := w.writeBatch([]plog.Record{rec})
		w.mu.RUnlock()
		if err != nil {
			w.reportError(err)
		}
		return err
	}

	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return ErrClosed
	}
	if w.blockOnFull {
		w.ch <- rec
		return nil
	}
	select {
	case w.ch <- rec:
	default:
		w.dropped.Add(1)
	}
	return nil
}

// Close 停止接收新记录，刷新队列中剩余记录并等待后台写入完成。
// 不会关闭传入的 *sql.DB。重复调用安全。
// 若期间发生过写入错误，返回最后一个错误。
func (w *Writer) Close() error {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		if w.ch != nil {
			close(w.ch)
		}
	}
	w.mu.Unlock()

	if w.done != nil {
		<-w.done
	}

	w.errMu.Lock()
	err := w.lastErr
	w.errMu.Unlock()
	return err
}

// Dropped 返回因队列满而被丢弃的日志记录数。
func (w *Writer) Dropped() uint64 { return w.dropped.Load() }

func (w *Writer) run() {
	defer close(w.done)

	ticker := time.NewTicker(w.flushInterval)
	defer ticker.Stop()

	batch := make([]plog.Record, 0, w.batchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := w.writeBatch(batch); err != nil {
			w.reportError(err)
		}
		batch = batch[:0]
	}

	for {
		select {
		case rec, ok := <-w.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, rec)
			if len(batch) >= w.batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func (w *Writer) writeContext() (context.Context, context.CancelFunc) {
	if w.writeTimeout > 0 {
		return context.WithTimeout(context.Background(), w.writeTimeout)
	}
	return context.WithCancel(context.Background())
}

func (w *Writer) writeBatch(recs []plog.Record) error {
	if len(recs) == 0 {
		return nil
	}

	query := w.buildInsertSQL(len(recs))
	args := make([]any, 0, len(recs)*len(w.columns))
	for _, rec := range recs {
		for _, col := range w.columns {
			args = append(args, col.value(rec))
		}
	}

	attempts := w.retryAttempts
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 && w.retryDelay > 0 {
			time.Sleep(w.retryDelay)
		}
		ctx, cancel := w.writeContext()
		_, err := w.db.ExecContext(ctx, query, args...)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
	}
	return fmt.Errorf("plogdb: 批量写入 %d 条日志失败: %w", len(recs), lastErr)
}

func (w *Writer) buildInsertSQL(rows int) string {
	var b strings.Builder
	b.Grow(64 + rows*len(w.columns)*4)
	b.WriteString("INSERT INTO ")
	b.WriteString(w.quotedTable)
	b.WriteString(" (")
	for i, col := range w.quotedColumns {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(col)
	}
	b.WriteString(") VALUES ")

	n := 1
	for r := 0; r < rows; r++ {
		if r > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		for i := range w.columns {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(w.dialect.Placeholder(n))
			n++
		}
		b.WriteByte(')')
	}
	return b.String()
}

func (w *Writer) reportError(err error) {
	if err == nil {
		return
	}
	w.errMu.Lock()
	w.lastErr = err
	w.errMu.Unlock()
	if w.onError != nil {
		w.onError(err)
	}
}
