// Package plog 是一个零第三方依赖的 Go 日志库：文件输出、控制台彩色输出、
// 按大小轮转与 gzip 压缩、异步写入。
//
// 本包（核心）不 import 任何第三方包，因此只使用核心功能时不会把 Web 框架
// 及其依赖链带进二进制。Gin / Fiber / GORM 适配器位于 ploggin、plogfiber、
// ploggorm 子包，需要时按需导入：
//
//	import (
//		"github.com/phrynus/plog"
//		"github.com/phrynus/plog/ploggin"
//	)
package plog

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Level 表示日志级别。
type Level uint8

const (
	LevelDebug Level = iota // 调试信息
	LevelInfo               // 正常运行信息
	LevelWarn               // 警告，不影响运行
	LevelError              // 错误，需要关注
	LevelNone               // 用于关闭输出
)

// levelNames 级别名称表，包级常量避免每次调用重新分配。
var levelNames = [...]string{"DEBUG", "INFO", "WARN", "ERROR", "NONE"}

// String 返回级别名称，兼容 fmt.Stringer。
func (lvl Level) String() string {
	if lvl > LevelNone {
		return "UNKNOWN"
	}
	return levelNames[lvl]
}

// Int 将级别名称转换为对应的 Level，大小写不敏感：
//
//	Int("debug") // LevelDebug
//	Int("Debug") // LevelDebug
//	Int("DEBUG") // LevelDebug
//	Int("Warn")  // LevelWarn
//	Int("none")  // LevelNone
//
// 名称前后的空白会被忽略；无法识别的名称返回 LevelNone，即关闭输出。
// 典型用法：从配置项 / 环境变量中读取级别，如
//
//	cfg.MinLevel = plog.Int(os.Getenv("LOG_LEVEL"))
func Int(name string) Level {
	name = strings.TrimSpace(name)
	for i, n := range levelNames {
		if strings.EqualFold(name, n) {
			return Level(i)
		}
	}
	return LevelNone
}

// Config 是日志器的配置，所有字段均可选（Filename 除外）。
type Config struct {
	// Filename 日志文件路径（必填）。
	Filename string

	// MaxSize 单个日志文件最大字节数，超过后自动轮转，默认 50MB。
	MaxSize int64

	// MinLevel 最低记录级别，低于此级别的日志会被丢弃，默认 DEBUG。
	MinLevel Level

	// StdoutLevel 同时输出到控制台的最低级别，NONE 表示不输出到控制台，默认 INFO。
	StdoutLevel Level

	// Color 控制台是否启用 ANSI 彩色输出，默认 true。
	Color bool

	// FileLine 是否在日志中记录调用位置（文件名:行号），默认 true。
	FileLine bool

	// Tag 日志标识符，会出现在每行日志的 [TAG] 中，默认 "MAIN"。
	Tag string

	// BufferSize 异步模式下 channel 缓冲区大小，默认 4096。
	// 缓冲区满时新日志会被丢弃（非阻塞发送）。
	BufferSize int

	// Compress 是否在轮转后自动 gzip 压缩旧日志文件，默认 false。
	Compress bool

	// MaxBackups 保留的压缩日志文件最大数量，超过部分会被自动删除，默认 5。
	// 仅在 Compress 为 true 时生效。
	MaxBackups int

	// Receipt 日志写入回执，默认 nil（不回调）。
	// 每次文件缓冲区实际写入磁盘后，会把本次写入的日志记录数组回调给它；
	// 也可在运行时通过 Log.AttachReceipt 额外挂载。
	Receipt Receipt
}

// Record 是一条日志记录的快照，供写入回执与 Sink 使用。
//
// Fields 中的 map 只读共享，Receipt 或 Sink 如需长期保存应自行复制。
type Record struct {
	Time    time.Time
	Level   Level
	Tag     string
	Message string
	File    string
	Line    int
	Fields  map[string]any
}

// Receipt 是日志写入回执：每次文件缓冲区实际写入磁盘后，
// 会把本次写入的日志记录数组回调给它。
//
// 回执在后台写入协程中同步调用，需快速返回且不要阻塞或回调 Log 的方法。
// records 由库传入，回调返回后不会被库改写，但也不应被回调修改。
type Receipt func(records []Record)

// Sink 是日志记录的扩展输出目标（例如数据库、消息队列）。
//
// Write 会在后台写入协程中同步调用，实现必须快速返回且不能阻塞；
// 需要异步、批量或重试时应在 Sink 内部自行处理。
type Sink interface {
	Write(rec Record) error
}

// SinkCloser 是 Sink 的可选接口，若实现则 Log.Close 会调用 Close 释放资源。
type SinkCloser interface {
	Close() error
}

// SinkFlusher 是 Sink 的可选接口，若实现则 Log.Flush 会调用 Flush 刷新其内部缓冲。
type SinkFlusher interface {
	Flush() error
}

// ──────────────────────────── Log ────────────────────────────

// Log 是日志记录器实例，并发安全。
//
// 通过 New() 创建，使用完毕必须调用 Close() 以确保缓冲区落盘。
// 通过 Sub() 可创建共享底层资源的子日志器（不同 tag），子日志器无需 Close。
type Log struct {
	cfg    Config
	mu     sync.Mutex
	file   *os.File
	buf    bytes.Buffer  // 文件写入缓冲区
	cbuf   bytes.Buffer  // 控制台输出缓冲区（writeConsole 复用，避免每行分配）
	size   int64         // 当前文件已写入字节数（近似）
	closed *int32        // 原子关闭标记（派生日志器共享）
	sendMu *sync.RWMutex // 协调发送与关闭 channel（派生日志器共享）
	sub    bool          // 为 true 表示是 Sub 创建的子日志器，Close 不关文件

	// 扩展输出端、结构化字段与写入回执（子日志器共享 sinks/receipt）
	sinks   *sinkList
	fields  map[string]any
	receipt *receiptBox
	pending []Record // 待回执的本批已写入记录，仅父日志器使用（受 mu 保护）

	// 异步模式专用
	ch      chan *logEntry     // 日志条目通道
	flushCh chan chan struct{} // Flush 请求通道（派生日志器共享）
	done    chan struct{}      // 后台 goroutine 退出信号
	pool    *sync.Pool         // logEntry 对象池（派生日志器共享）

	// 压缩协程追踪
	cw sync.WaitGroup
}

// logEntry 是一条待写入的日志条目。
type logEntry struct {
	Level  Level
	msg    string
	file   string // 调用文件名（不含路径）
	line   int    // 调用行号
	ts     time.Time
	tag    string
	fields map[string]any
}

// record 生成给 Sink 使用的记录快照。
func (e *logEntry) record() Record {
	return Record{
		Time:    e.ts,
		Level:   e.Level,
		Tag:     e.tag,
		Message: e.msg,
		File:    e.file,
		Line:    e.line,
		Fields:  e.fields,
	}
}

// sinkList 保存一组共享的 Sink。读取路径零分配且无锁：
// add 极少发生，写入时构造新的不可变切片并原子替换。
type sinkList struct {
	mu  sync.Mutex
	ptr atomic.Pointer[[]Sink]
}

func (s *sinkList) add(list ...Sink) {
	if len(list) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var cur []Sink
	if p := s.ptr.Load(); p != nil {
		cur = *p
	}
	next := make([]Sink, len(cur), len(cur)+len(list))
	copy(next, cur)
	for _, sink := range list {
		if sink != nil {
			next = append(next, sink)
		}
	}
	s.ptr.Store(&next)
}

func (s *sinkList) list() []Sink {
	if p := s.ptr.Load(); p != nil {
		return *p
	}
	return nil
}

func newEntryPool() *sync.Pool {
	return &sync.Pool{New: func() any { return &logEntry{} }}
}

// receiptBox 以原子方式保存回执，支持运行时安全挂载或清除。
type receiptBox struct {
	fn atomic.Pointer[Receipt]
}

func newReceiptBox(fn Receipt) *receiptBox {
	b := &receiptBox{}
	b.set(fn)
	return b
}

func (b *receiptBox) set(fn Receipt) {
	if fn == nil {
		b.fn.Store(nil)
		return
	}
	b.fn.Store(&fn)
}

func (b *receiptBox) get() Receipt {
	if p := b.fn.Load(); p != nil {
		return *p
	}
	return nil
}

// ──────────────────────────── 构造函数 ────────────────────────────

// New 根据配置创建一个 Log 并打开日志文件。
// 文件所在目录会自动创建。
func New(cfg Config) (*Log, error) {
	if cfg.Filename == "" {
		return nil, fmt.Errorf("log: Filename 不能为空")
	}

	// 应用文档约定的默认值。
	// 注意：Go 零值无法区分“未设置”与显式传入 0/false，这里统一按文档默认覆盖，
	// 因此无法通过零值显式关闭 Color / FileLine，也无法把 StdoutLevel 设为 DEBUG。
	if cfg.BufferSize <= 0 {
		cfg.BufferSize = 4096
	}
	if cfg.MaxSize <= 0 {
		cfg.MaxSize = 50 << 20 // 50MB
	}
	if !cfg.Color {
		cfg.Color = true
	}
	if !cfg.FileLine {
		cfg.FileLine = true
	}
	if cfg.Tag == "" {
		cfg.Tag = "MAIN"
	}
	if cfg.MaxBackups <= 0 {
		cfg.MaxBackups = 5
	}

	dir := filepath.Dir(cfg.Filename)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("log: mkdir %s: %w", dir, err)
	}

	f, err := os.OpenFile(cfg.Filename, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("log: open %s: %w", cfg.Filename, err)
	}

	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("log: stat %s: %w", cfg.Filename, err)
	}

	l := &Log{
		cfg:     cfg,
		file:    f,
		size:    fi.Size(),
		closed:  new(int32),
		sendMu:  new(sync.RWMutex),
		sinks:   &sinkList{},
		receipt: newReceiptBox(cfg.Receipt),
		pool:    newEntryPool(),
	}

	l.ch = make(chan *logEntry, cfg.BufferSize)
	l.flushCh = make(chan chan struct{})
	l.done = make(chan struct{})
	go l.run()

	return l, nil
}

// ──────────────────────────── 公开方法 ────────────────────────────

// Debug 记录 DEBUG 级别日志。
func (l *Log) Debug(args ...any) { l.log(LevelDebug, "", args) }

// Debugf 记录 DEBUG 级别格式化日志。
func (l *Log) Debugf(format string, args ...any) { l.log(LevelDebug, format, args) }

// Info 记录 INFO 级别日志。
func (l *Log) Info(args ...any) { l.log(LevelInfo, "", args) }

// Infof 记录 INFO 级别格式化日志。
func (l *Log) Infof(format string, args ...any) { l.log(LevelInfo, format, args) }

// Warn 记录 WARN 级别日志。
func (l *Log) Warn(args ...any) { l.log(LevelWarn, "", args) }

// Warnf 记录 WARN 级别格式化日志。
func (l *Log) Warnf(format string, args ...any) { l.log(LevelWarn, format, args) }

// Error 记录 ERROR 级别日志。
func (l *Log) Error(args ...any) { l.log(LevelError, "", args) }

// Errorf 记录 ERROR 级别格式化日志。
func (l *Log) Errorf(format string, args ...any) { l.log(LevelError, format, args) }

// Flush 将此前产生的日志刷新到底层输出：等待并处理已排队的日志条目，
// 将文件缓冲区写入磁盘并触发写入回执，再调用实现了 SinkFlusher 的 Sink.Flush。
// Sink.Flush 的错误由 Sink 自行上报。
func (l *Log) Flush() {
	if l.flushCh == nil || l.done == nil {
		return
	}
	ack := make(chan struct{})
	select {
	case l.flushCh <- ack:
	case <-l.done:
		return
	}
	<-ack
}

// flushSinks 调用所有实现了 SinkFlusher 的输出端刷新缓冲。
func (l *Log) flushSinks() {
	if l.sinks == nil {
		return
	}
	for _, sink := range l.sinks.list() {
		if flusher, ok := sink.(SinkFlusher); ok {
			_ = flusher.Flush()
		}
	}
}

// deliverReceipt 将本次写入的日志数组回调给当前挂载的回执。
func (l *Log) deliverReceipt(records []Record) {
	if len(records) == 0 || l.receipt == nil {
		return
	}
	if fn := l.receipt.get(); fn != nil {
		fn(records)
	}
}

// Close 关闭日志器，刷新缓冲区并关闭文件。
// 重复调用安全。子日志器（Sub 创建）的 Close 是空操作。
// 会等待所有压缩协程完成后才返回。
func (l *Log) Close() error {
	if l.sub {
		return nil
	}
	if !atomic.CompareAndSwapInt32(l.closed, 0, 1) {
		return nil
	}

	l.sendMu.Lock()
	if l.ch != nil {
		close(l.ch)
	}
	l.sendMu.Unlock()
	if l.done != nil {
		<-l.done // 等待后台 goroutine 退出（退出前已完成刷新与回执）
	}

	l.cw.Wait()         // 等待所有压缩协程完成
	l.pruneOldBackups() // 最终清理：此时所有 .gz 均已关闭，可确定删除过期备份

	var firstErr error
	if err := l.file.Close(); err != nil {
		firstErr = err
	}
	if l.sinks != nil {
		for _, sink := range l.sinks.list() {
			if closer, ok := sink.(SinkCloser); ok {
				if err := closer.Close(); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
	}
	return firstErr
}

// SubOption 用于在创建子日志器时覆盖从父日志器继承的配置。
type SubOption func(*Config)

// WithFileLine 设置子日志器是否记录调用位置（file:line）。
func WithFileLine(v bool) SubOption {
	return func(cfg *Config) { cfg.FileLine = v }
}

// Sub 创建一个共享底层资源但使用不同 tag 的子日志器。
// 子日志器与父日志器写入同一文件、共享同一异步通道，仅 tag 不同。
// 子日志器不需要（也不应该）调用 Close，关闭父日志器即可。
//
// 可选传入 SubOption 覆盖继承的配置，例如：
//
//	sub := l.Sub("GORM", WithFileLine(false))
func (l *Log) Sub(tag string, opts ...SubOption) *Log {
	cfg := l.cfg
	cfg.Tag = tag
	for _, opt := range opts {
		opt(&cfg)
	}
	return l.derive(cfg, l.fields)
}

// Config 返回日志器当前配置的副本。
func (l *Log) Config() Config { return l.cfg }

// derive 基于当前日志器创建共享底层资源的派生日志器（Sub / WithFields 共用）。
func (l *Log) derive(cfg Config, fields map[string]any) *Log {
	sinks := l.sinks
	if sinks == nil {
		sinks = &sinkList{}
	}
	receipt := l.receipt
	if receipt == nil {
		receipt = newReceiptBox(nil)
	}
	return &Log{
		cfg:     cfg,
		file:    l.file,
		ch:      l.ch,
		flushCh: l.flushCh,
		done:    l.done,
		pool:    l.pool,
		closed:  l.closed,
		sendMu:  l.sendMu,
		sub:     true,
		sinks:   sinks,
		receipt: receipt,
		fields:  fields,
	}
}

// AttachReceipt 挂载或替换日志写入回执；传入 nil 可清除回执。
// 每次文件缓冲区实际写入后，本次写入的日志记录数组会回调给回执。
// 回执在后台写入协程中同步调用，需快速返回且不要回调 Log 的方法。
// 回执在 Sub / WithFields 派生的日志器之间共享。
func (l *Log) AttachReceipt(receipt Receipt) {
	if l.receipt == nil {
		l.receipt = newReceiptBox(nil)
	}
	l.receipt.set(receipt)
}

// AddSink 注册一个或多个日志输出目标。
// Sink 在当前日志器及其 Sub / WithFields 派生的日志器之间共享。
// 重复注册同一个 Sink 会造成重复输出，需调用方自行避免。
func (l *Log) AddSink(sinks ...Sink) {
	if l.sinks == nil {
		l.sinks = &sinkList{}
	}
	l.sinks.add(sinks...)
}

// WithFields 返回一个附带结构化字段的派生日志器，共享底层文件、异步通道、Sink 与回执。
// 派生日志器不需要调用 Close，关闭父日志器即可。
// 传入的 fields 会被复制，重复调用按 key 合并；日志文本格式不受影响，
// 字段会通过 Record.Fields 传递给 Sink 与 Receipt。
func (l *Log) WithFields(fields map[string]any) *Log {
	if len(fields) == 0 {
		return l
	}
	merged := make(map[string]any, len(l.fields)+len(fields))
	for k, v := range l.fields {
		merged[k] = v
	}
	for k, v := range fields {
		merged[k] = v
	}
	return l.derive(l.cfg, merged)
}

// WithField 是 WithFields 的单字段便捷形式。
func (l *Log) WithField(key string, value any) *Log {
	return l.WithFields(map[string]any{key: value})
}

// ──────────────────── 包级默认日志器（零配置直接用） ────────────────────

var (
	std     *Log
	stdOnce sync.Once
)

// stdInit 初始化默认日志器（懒加载，首次调用自动触发）。
func stdInit() *Log {
	stdOnce.Do(func() {
		var err error
		std, err = New(Config{
			Filename:    "app.log",  // 日志文件路径（必填）
			MaxSize:     50 << 20,   // 单个文件最大 50MB，超过自动轮转
			MinLevel:    LevelDebug, // 最低记录级别 Debug
			StdoutLevel: 1,          // 控制台输出最低级别 Info
			Color:       true,       // 控制台 ANSI 彩色
			FileLine:    true,       // 记录调用位置 file:line
			Tag:         "MAIN",     // 日志标识符
			BufferSize:  4096,       // 异步缓冲大小
			Compress:    true,       // 轮转后 gzip 压缩
			MaxBackups:  5,          // 保留的压缩备份数
		})
		if err != nil {
			panic("log: default init failed: " + err.Error())
		}
	})
	return std
}

// Default 返回当前现有默认日志器，首次调用时按默认配置懒加载初始化。
// 需要把 plog 交给框架适配器（如 ploggin / ploggorm）时使用。
func Default() *Log { return stdInit() }

// SetDefault 设置当前现有默认日志器的配置。
func SetDefault(cfg Config) {
	stdOnce.Do(func() {
		var err error
		std, err = New(cfg)
		if err != nil {
			panic("log: SetDefault failed: " + err.Error())
		}
	})
}

// Debug 包级快捷函数，自动使用默认日志器（懒加载，零配置）。
func Debug(args ...any) { stdInit().log(LevelDebug, "", args) }

// Debugf 包级快捷函数。
func Debugf(format string, args ...any) { stdInit().log(LevelDebug, format, args) }

// Info 包级快捷函数。
func Info(args ...any) { stdInit().log(LevelInfo, "", args) }

// Infof 包级快捷函数。
func Infof(format string, args ...any) { stdInit().log(LevelInfo, format, args) }

// Warn 包级快捷函数。
func Warn(args ...any) { stdInit().log(LevelWarn, "", args) }

// Warnf 包级快捷函数。
func Warnf(format string, args ...any) { stdInit().log(LevelWarn, format, args) }

// Error 包级快捷函数。
func Error(args ...any) { stdInit().log(LevelError, "", args) }

// Errorf 包级快捷函数。
func Errorf(format string, args ...any) { stdInit().log(LevelError, format, args) }

// AttachReceipt 为包级默认日志器挂载写入回执。
func AttachReceipt(receipt Receipt) { stdInit().AttachReceipt(receipt) }

// Close 关闭默认日志器。
func Close() {
	if std != nil {
		std.Close()
	}
}

// ──────────────────────────── 异步 goroutine ────────────────────────────

// run 是异步模式的后台写入协程。
func (l *Log) run() {
	defer close(l.done)

	// 定时刷新 ticker（每秒）
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case e, ok := <-l.ch:
			if !ok {
				l.flushAll()
				return
			}
			l.handleEntry(e)
		case ack := <-l.flushCh:
			// 先处理完此前已入队的日志，再统一刷新文件与 Sink。
			if !l.drainQueue() {
				l.flushAll()
				close(ack)
				return
			}
			l.flushAll()
			close(ack)
		case <-ticker.C:
			l.flushFile()
		}
	}
}

// handleEntry 处理一条日志并回收日志条目对象。
func (l *Log) handleEntry(e *logEntry) {
	l.process(e)
	l.putEntry(e)
}

// putEntry 清理敏感引用后回收日志条目。
func (l *Log) putEntry(e *logEntry) {
	e.msg = ""
	e.file = ""
	e.tag = ""
	e.fields = nil
	l.pool.Put(e)
}

// drainQueue 处理通道中当前已排队的日志；若通道已关闭返回 false。
// 最多处理快照长度的记录，避免持续高并发写入导致 Flush 饥饿。
func (l *Log) drainQueue() bool {
	n := len(l.ch)
	for i := 0; i < n; i++ {
		select {
		case e, ok := <-l.ch:
			if !ok {
				return false
			}
			l.handleEntry(e)
		default:
			return true
		}
	}
	return true
}

// flushFile 刷新文件缓冲区并触发本批写入回执，不刷新 Sink。
func (l *Log) flushFile() {
	l.mu.Lock()
	flushed := l.flush()
	l.mu.Unlock()
	l.deliverReceipt(flushed)
}

// flushAll 刷新文件缓冲区、触发写入回执并刷新所有扩展输出端。
func (l *Log) flushAll() {
	l.flushFile()
	l.flushSinks()
}

// process 处理一条日志（写文件、写控制台、必要时轮转，并触发回执与 Sink）。
func (l *Log) process(e *logEntry) {
	var rec Record
	hasRec := false
	if l.receipt != nil && l.receipt.get() != nil {
		rec = e.record()
		hasRec = true
	}

	l.mu.Lock()

	// 直接写入文件缓冲区，避免构造中间字符串
	l.formatTo(&l.buf, e)
	l.buf.WriteByte('\n')

	// 控制台输出
	if e.Level >= l.cfg.StdoutLevel && l.cfg.StdoutLevel != LevelNone {
		l.writeConsole(e)
	}

	if hasRec {
		l.pending = append(l.pending, rec)
	}

	// 条件刷新 写缓冲区超过 4KB、或是子日志器同步模式时刷新。
	var flushed []Record
	if l.buf.Len() >= 4096 || l.sub {
		flushed = l.flush()
	}
	l.mu.Unlock()

	// 锁外触发回执与 Sink，避免回调阻塞或回调 Log 引发死锁。
	l.deliverReceipt(flushed)

	if l.sinks == nil {
		return
	}
	if sinks := l.sinks.list(); len(sinks) > 0 {
		if !hasRec {
			rec = e.record()
		}
		for _, sink := range sinks {
			if err := sink.Write(rec); err != nil {
				fmt.Fprintf(os.Stderr, "log: sink write error: %v\n", err)
			}
		}
	}
}

// formatTo 将一条日志格式化为 [TAG][2006/01/02 15:04:05.000][Level] file:line message 写入 buf（不含换行）。
func (l *Log) formatTo(b *bytes.Buffer, e *logEntry) {
	b.Grow(128)

	b.WriteByte('[')
	b.WriteString(e.tag)
	b.WriteString("][")
	appendTime(b, e.ts, true)
	b.WriteString("][")
	b.WriteString(levelNames[e.Level])
	b.WriteByte(']')
	if e.file != "" {
		b.WriteByte(' ')
		b.WriteString(e.file)
		b.WriteByte(':')
		appendInt(b, e.line, 0)
	}
	b.WriteByte(' ')
	b.WriteString(e.msg)
}

// appendTime 将时间写入 buf，避免 t.Format 的字符串分配。
// withDate 为 true 时输出完整日期，否则只输出时分秒。
func appendTime(b *bytes.Buffer, t time.Time, withDate bool) {
	if withDate {
		y, m, d := t.Date()
		appendInt(b, y, 4)
		b.WriteByte('/')
		appendInt(b, int(m), 2)
		b.WriteByte('/')
		appendInt(b, d, 2)
		b.WriteByte(' ')
	}
	hh, mm, ss := t.Clock()
	appendInt(b, hh, 2)
	b.WriteByte(':')
	appendInt(b, mm, 2)
	b.WriteByte(':')
	appendInt(b, ss, 2)
	b.WriteByte('.')
	appendInt(b, t.Nanosecond()/1e6, 3)
}

// appendInt 以固定最小宽度写入十进制整数，高位补零（width<=0 时不补零）。
func appendInt(b *bytes.Buffer, v, width int) {
	var tmp [24]byte
	if width < 0 {
		width = 0
	}
	if width > len(tmp) {
		width = len(tmp)
	}
	i := len(tmp)
	neg := v < 0
	var u uint64
	if neg {
		u = uint64(-(v + 1)) + 1
	} else {
		u = uint64(v)
	}
	for u > 0 {
		i--
		tmp[i] = byte('0' + u%10)
		u /= 10
	}
	if i == len(tmp) { // v == 0
		i--
		tmp[i] = '0'
	}
	for i > len(tmp)-width {
		i--
		tmp[i] = '0'
	}
	if neg {
		i--
		tmp[i] = '-'
	}
	b.Write(tmp[i:])
}

// writeConsole 输出到控制台（支持 ANSI 彩色）。
// 复用 l.cbuf 避免每行多次分配；调用方必须持有 l.mu。
func (l *Log) writeConsole(e *logEntry) {
	b := &l.cbuf
	b.Reset()
	b.Grow(96)

	if !l.cfg.Color {
		// 无彩色模式，与文件格式一致
		b.WriteByte('[')
		b.WriteString(e.tag)
		b.WriteString("][")
		appendTime(b, e.ts, false)
		b.WriteString("][")
		b.WriteString(levelNames[e.Level])
		b.WriteByte(']')
		if e.file != "" {
			b.WriteByte(' ')
			b.WriteString(e.file)
			b.WriteByte(':')
			appendInt(b, e.line, 0)
		}
		b.WriteByte(' ')
		b.WriteString(e.msg)
		b.WriteByte('\n')
		os.Stdout.Write(b.Bytes())
		return
	}

	// 彩色模式：[TAG][time][Level] file:line message
	appendAnsi(b, 0, cWhite)
	b.WriteByte('[')
	b.WriteString(e.tag)
	b.WriteByte(']')
	b.WriteString(ansiReset)

	appendAnsi(b, 0, cGray)
	b.WriteByte('[')
	appendTime(b, e.ts, false)
	b.WriteByte(']')
	b.WriteString(ansiReset)

	var bg int
	switch e.Level {
	case LevelDebug:
		bg = cBlue
	case LevelInfo:
		bg = cGreen
	case LevelWarn:
		bg = cOrange
	case LevelError:
		bg = cRed
	}
	appendAnsi(b, bg, cWhite)
	b.WriteByte('[')
	b.WriteString(levelNames[e.Level])
	b.WriteByte(']')
	b.WriteString(ansiReset)

	if e.file != "" {
		b.WriteByte(' ')
		b.WriteString(e.file)
		b.WriteByte(':')
		appendInt(b, e.line, 0)
	}
	b.WriteByte(' ')
	b.WriteString(e.msg)
	b.WriteByte('\n')

	os.Stdout.Write(b.Bytes())
}

// flush 将缓冲区写入文件，必要时轮转；返回本次实际写入的日志记录数组，
// 调用方需在解锁后通过 deliverReceipt 触发回执。
// 调用方必须持有 l.mu。
func (l *Log) flush() []Record {
	flushed := l.pending
	l.pending = nil
	if l.buf.Len() == 0 {
		return flushed
	}
	n, err := l.file.Write(l.buf.Bytes())
	if err != nil {
		fmt.Fprintf(os.Stderr, "log: flush error: %v\n", err)
	}
	l.size += int64(n)
	l.buf.Reset()

	// 子日志器共享父日志器的文件，轮转只能由父日志器执行
	if !l.sub && l.size >= l.cfg.MaxSize {
		l.rotate()
	}
	return flushed
}

// rotate 轮转当前日志文件：落盘 → 关闭 → 重命名 → 新建。
// 调用方必须持有 l.mu。
func (l *Log) rotate() {
	// 防御性落盘：确保所有缓冲数据写入旧文件后再关闭
	if l.buf.Len() > 0 {
		if _, err := l.file.Write(l.buf.Bytes()); err != nil {
			fmt.Fprintf(os.Stderr, "log: rotate flush error: %v\n", err)
		}
		l.buf.Reset()
	}
	if err := l.file.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "log: rotate close error: %v\n", err)
	}

	// 纳秒时间戳避免同一毫秒内多次轮转的文件名冲突
	now := time.Now()
	ts := now.Format("20060102.150405") + fmt.Sprintf(".%09d", now.Nanosecond())
	ext := filepath.Ext(l.cfg.Filename)
	base := strings.TrimSuffix(l.cfg.Filename, ext)
	backup := fmt.Sprintf("%s.%s%s", base, ts, ext)

	renamed := false
	if err := os.Rename(l.cfg.Filename, backup); err != nil {
		fmt.Fprintf(os.Stderr, "log: rotate rename: %v\n", err)
	} else {
		renamed = true
	}

	f, err := os.OpenFile(l.cfg.Filename, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "log: rotate open: %v\n", err)
		return
	}

	// 如果 rename 失败，文件没被移走，获取实际大小
	if !renamed {
		fi, _ := f.Stat()
		l.size = fi.Size()
	} else {
		l.size = 0
	}
	l.file = f

	// 仅 rename 成功时才压缩（否则文件还在原地，下次轮转再处理）
	if l.cfg.Compress && renamed {
		l.cw.Add(1)
		logDir := filepath.Join(filepath.Dir(l.cfg.Filename), "log")
		dstPath := filepath.Join(logDir, filepath.Base(backup)+".gz")
		go func() {
			defer l.cw.Done()
			compressTo(backup, dstPath)
			l.pruneOldBackups()
		}()
	}
}

// compressTo 将 srcPath 压缩为 dstPath 并删除原文件。
// 先写入同目录临时文件再原子重命名，避免产生未完成的压缩文件。
func compressTo(srcPath, dstPath string) {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "log: compress mkdir: %v\n", err)
		return
	}

	src, err := os.Open(srcPath)
	if err != nil {
		return
	}

	tmp, err := os.CreateTemp(dir, ".plog-*.tmp")
	if err != nil {
		src.Close()
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	gw := gzip.NewWriter(tmp)
	_, copyErr := io.Copy(gw, src)
	src.Close() // 先关源文件，Windows 才能删除
	gzipErr := gw.Close()
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if copyErr != nil || gzipErr != nil || syncErr != nil || closeErr != nil {
		return
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		fmt.Fprintf(os.Stderr, "log: compress rename: %v\n", err)
		return
	}
	_ = os.Remove(srcPath)
}

// pruneOldBackups 清理 log 目录中的旧压缩日志，仅保留最近 MaxBackups 份。
// 压缩文件名按时间戳生成，字典序即时间序，最旧的排在最前。
func (l *Log) pruneOldBackups() {
	if l.cfg.MaxBackups <= 0 {
		return
	}

	// 多个压缩协程可能并发触发清理，串行化避免重复删除同一个文件。
	l.mu.Lock()
	defer l.mu.Unlock()

	dir := filepath.Join(filepath.Dir(l.cfg.Filename), "log")
	matches, err := filepath.Glob(filepath.Join(dir, "*.gz"))
	if err != nil {
		return
	}
	sort.Strings(matches)
	if len(matches) <= l.cfg.MaxBackups {
		return
	}

	// 删除最旧的 (len - MaxBackups) 份。
	// 删除失败通常是 Windows 下文件正被其他压缩协程占用（瞬时），忽略即可：
	// 后续 prune 会重试，Close 时还有一次最终清理兜底。
	for _, m := range matches[:len(matches)-l.cfg.MaxBackups] {
		_ = os.Remove(m)
	}
}

// sendEntry 非阻塞发送，channel 满时直接丢弃并回收条目。
func (l *Log) sendEntry(e *logEntry) {
	l.sendMu.RLock()
	if atomic.LoadInt32(l.closed) == 1 {
		l.sendMu.RUnlock()
		l.putEntry(e)
		return
	}
	select {
	case l.ch <- e:
	default:
		// channel 满，丢弃（高并发保护）
		l.putEntry(e)
	}
	l.sendMu.RUnlock()
}

// log 是核心日志记录入口。args 以切片传入，避免与 printf 风格判断混淆。
func (l *Log) log(Level Level, format string, args []any) {
	if Level < l.cfg.MinLevel {
		return
	}
	if atomic.LoadInt32(l.closed) == 1 {
		return
	}

	var msg string
	if format == "" {
		if len(args) == 1 {
			if s, ok := args[0].(string); ok {
				msg = strings.TrimSpace(s)
			} else {
				msg = strings.TrimSpace(fmt.Sprint(args[0]))
			}
		} else {
			msg = strings.TrimSpace(fmt.Sprint(args...))
		}
	} else {
		msg = fmt.Sprintf(format, args...)
	}

	entry := l.pool.Get().(*logEntry)
	entry.Level = Level
	entry.msg = msg
	entry.file = ""
	entry.line = 0
	entry.ts = time.Now()
	entry.tag = l.cfg.Tag
	entry.fields = l.fields

	// 获取调用位置（文件与行号分开存，延迟到写盘时再拼接，避免此处产生字符串分配）
	if l.cfg.FileLine {
		file, line := callerLocation()
		if file != "" {
			entry.file = file
			entry.line = line
		}
	}

	l.sendEntry(entry)
}

// modulePath 是本库的模块路径，用于识别并跳过库内部栈帧。
const modulePath = "github.com/phrynus/plog"

// inThisModule 判断函数完整名是否属于本库（含核心包与各框架适配子包）。
// 形如 github.com/phrynus/plog.(*Log).log 或 github.com/phrynus/plog/ploggin.Log.func1。
func inThisModule(fn string) bool {
	return strings.HasPrefix(fn, modulePath+".") || strings.HasPrefix(fn, modulePath+"/")
}

// callerLocation 返回真实调用方的文件名（不含路径）与行号。
// 跳过本库内部的所有栈帧（日志入口、框架适配器等），
// 避免包装方法被内联后 runtime.Caller 深度偏移，也避免日志里出现库自身的位置。
func callerLocation() (string, int) {
	var pcs [16]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		if !more {
			return "", 0
		}
		if inThisModule(fr.Function) {
			continue
		}
		return filepath.Base(fr.File), fr.Line
	}
}

// ──────────────────────────── ANSI color ────────────────────────────

// ansiReset 重置 ANSI 样式。
const ansiReset = "\x1b[0m"

// appendAnsi 将 ANSI 颜色转义前缀写入 buf（无分配）。
// bg 为背景色码（0 表示无背景），fg 为前景色码。
func appendAnsi(b *bytes.Buffer, bg, fg int) {
	b.WriteString("\x1b[")
	if bg == 0 {
		b.WriteString("38;5;")
	} else {
		b.WriteString("48;5;")
		appendInt(b, bg, 0)
		b.WriteString(";38;5;")
	}
	appendInt(b, fg, 0)
	b.WriteByte('m')
}

// 预定义的 ANSI 256 色盘色号。
const (
	cGreen  = 34  // 绿底 INFO
	cBlue   = 27  // 蓝底 DEBUG
	cOrange = 214 // 橙底 WARN
	cRed    = 160 // 红底 ERROR
	cGray   = 245 // 灰色，时间戳
	cWhite  = 255 // 白字
)
