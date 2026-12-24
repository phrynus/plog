# plog

`plog` 是一个轻量、并发安全、零第三方依赖的 Go 日志库。

它可以把日志写入文件，支持控制台彩色输出、按大小自动轮转、gzip 压缩、异步写入、结构化字段、自定义 Sink 和写入回执（Receipt）。核心包只使用 Go 标准库；Gin、Fiber、GORM 适配器位于独立子包，按需引入，不会给只写文件日志的项目增加框架依赖。

## 特性

- 四级日志：`DEBUG`、`INFO`、`WARN`、`ERROR`
- 异步写入，日志格式化开销低
- 按文件大小自动轮转，可选 gzip 压缩和过期备份清理
- 控制台 ANSI 彩色输出
- `Sub()` 子日志器，用不同 tag 区分模块
- `WithFields()` 结构化字段，适合携带 `user_id`、`trace_id` 等上下文
- `AddSink()` 扩展输出端，可接入数据库、消息队列等
- `Receipt` 写入回执，每次文件写入后拿到本次写入的日志数组
- 包级快捷函数，零配置即可使用
- 核心包不依赖第三方库，框架适配器独立成子包

## 安装

```bash
go get github.com/phrynus/plog
```

## 快速开始

最简单的用法是使用包级函数，它们会自动初始化一个默认日志器：

```go
package main

import "github.com/phrynus/plog"

func main() {
	defer plog.Close()

	plog.Info("服务启动")
	plog.Warnf("user %d not found", 42)
}
```

默认日志器会写入 `app.log`，控制台输出 `INFO` 及以上级别日志。

## 核心概念

| 概念 | 说明 |
| ---- | ---- |
| `Log` | 日志器实例，通过 `plog.New` 创建，内部异步写入且并发安全 |
| `Record` | 一条日志快照，包含 `Time`、`Level`、`Tag`、`Message`、`File`、`Line`、`Fields` |
| `Sub(tag)` | 创建共享文件与异步队列的子日志器，只改变 tag 等配置 |
| `WithFields()` | 派生携带结构化字段的日志器，字段会放入 `Record.Fields` |
| `Sink` | 扩展输出端，每处理一条日志就会调用 `Write(Record)` |
| `Receipt` | 写入回执，每次文件缓冲区实际写入后调用 `Receipt([]Record)` |

### Sink 和 Receipt 怎么选？

| 扩展点 | 触发时机 | 收到内容 | 适合场景 |
| ------ | -------- | -------- | -------- |
| `Sink` | 每处理一条日志时 | 单条 `Record` | 实时转发到数据库、消息队列、监控系统 |
| `Receipt` | 文件缓冲区实际写入磁盘后 | 本次写入的一批 `Record` | 审计、统计、批量落库、确认哪些日志已成功写入 |

## 配置

使用 `plog.New` 创建自己的日志器：

```go
l, err := plog.New(plog.Config{
	Filename:    "logs/app.log",       // 日志文件路径（必填）
	MaxSize:     50 << 20,             // 单文件最大 50MB，超过后自动轮转
	MinLevel:    plog.LevelInfo,       // 低于 INFO 的日志不记录
	StdoutLevel: plog.LevelInfo,       // 控制台输出 INFO 及以上级别
	Tag:         "MAIN",               // 默认标签
	Compress:    true,                 // 轮转后 gzip 压缩
	MaxBackups:  5,                    // 最多保留 5 份压缩备份
})
if err != nil {
	panic(err)
}
defer l.Close()

l.Info("server started")
```

常用配置项：

| 字段 | 作用 | 常用值 / 默认值 |
| ---- | ---- | --------------- |
| `Filename` | 日志文件路径（必填），目录会自动创建 | — |
| `MaxSize` | 单个日志文件最大字节数，超过后自动轮转 | 50MB |
| `MinLevel` | 低于该级别的日志会被丢弃 | `LevelDebug` |
| `StdoutLevel` | 控制台输出最低级别；`LevelNone` 表示关闭控制台 | `LevelInfo` |
| `Color` | 控制台是否启用 ANSI 彩色输出 | `true` |
| `FileLine` | 是否记录调用位置 `file:line` | `true` |
| `Tag` | 日志标签，显示为 `[TAG]` | `"MAIN"` |
| `BufferSize` | 异步队列缓冲区大小 | 4096 |
| `Compress` | 轮转后是否 gzip 压缩备份文件 | `false` |
| `MaxBackups` | 最多保留的压缩备份数量 | 5 |
| `Receipt` | 写入回执回调，默认不回调 | `nil` |

> 使用包级快捷函数时，可以用 `plog.SetDefault` 自定义默认日志器，但必须在第一次写日志前调用（通常放在 `init()` 中）。

## 日志级别

内置级别从低到高为：`LevelDebug`、`LevelInfo`、`LevelWarn`、`LevelError`，`LevelNone` 用于关闭输出。

`plog.Int` 可以把配置中的级别名称转换为 `Level`，大小写不敏感：

```go
cfg.MinLevel = plog.Int(os.Getenv("LOG_LEVEL"))

plog.Int("debug") // LevelDebug
plog.Int("Warn")  // LevelWarn
plog.Int("NONE")  // LevelNone
plog.Int("???")   // LevelNone，无法识别时关闭输出
```

## 结构化字段

`WithFields` 会创建一个共享底层文件与异步队列的派生日志器，并附带一组字段。字段会出现在 `Record.Fields` 中，供 `Sink` 或 `Receipt` 使用；不会改变文件日志的文本格式。

```go
l.WithFields(map[string]any{
	"user_id":  42,
	"trace_id": "abc-123",
}).Info("user login")

// 单字段便捷写法
l.WithField("order_id", 99).Warn("order timeout")
```

传入的 map 会被复制，后续修改原 map 不会影响已创建的派生日志器。

## 子日志器

`Sub` 用于按模块区分日志标签。子日志器与父日志器共享同一个文件和异步队列，不需要单独 `Close`：

```go
db := l.Sub("DB")
db.Debugf("query: %s", sql)

// 也可以覆盖继承的配置，例如关闭 file:line
trace := l.Sub("TRACE", plog.WithFileLine(false))
```

## 写入回执（Receipt）

`Receipt` 是“日志已经写入文件”的回执。每次文件缓冲区实际写入磁盘后，`plog` 会把本次写入的日志记录数组交给回执。

回执默认是空的，可以在初始化时设置：

```go
l, err := plog.New(plog.Config{
	Filename: "logs/app.log",
	Receipt: func(records []plog.Record) {
		fmt.Println("本次写入日志条数:", len(records))
		for _, rec := range records {
			fmt.Println(rec.Level, rec.Message, rec.Fields)
		}
	},
})
if err != nil {
	panic(err)
}
defer l.Close()

l.Info("hello receipt")
l.Flush() // 立即写入并触发回执
```

也可以在运行时额外挂载或替换回执：

```go
l.AttachReceipt(func(records []plog.Record) {
	for _, rec := range records {
		fmt.Println(rec.Time, rec.Level, rec.Message)
	}
})
```

`l.AttachReceipt(nil)` 可以清除回执。需要立即把当前日志写入并触发回执时，调用 `l.Flush()`。

注意：

- 回执在后台写入协程中同步调用，回调需要快速返回，不要阻塞。
- 不要在回执里回调 `Log` 的方法，以免造成阻塞或死锁。
- 回执会在 `Sub`、`WithFields` 派生的日志器之间共享。

## 扩展输出端（Sink）

`Sink` 用于实时接收每条日志，适合接入数据库、消息队列或其他存储。实现 `Write` 方法后，通过 `AddSink` 注册即可：

```go
type mySink struct{}

func (mySink) Write(rec plog.Record) error {
	// rec.Time / rec.Level / rec.Tag / rec.Message / rec.File / rec.Line / rec.Fields
	fmt.Println("sink:", rec.Message)
	return nil
}

func (mySink) Close() error { return nil }

l.AddSink(mySink{})
```

`Sink` 还可以按需实现两个可选接口：

- `plog.SinkFlusher`：实现 `Flush() error` 后，调用 `Log.Flush()` 会刷新该输出端
- `plog.SinkCloser`：实现 `Close() error` 后，调用 `Log.Close()` 会自动关闭该输出端

同样，`Write` 在后台协程中执行，应快速返回；耗时的持久化操作建议在 Sink 内自行异步批量处理。

## 运行示例

仓库中的 `test/main.go` 是一个可运行的完整回执示例：

```bash
go run ./test
```

输出类似：

```text
回执收到本次写入 2 条日志:
  [2026-12-24 14:35:21.553][INFO] hello receipt fields=map[]
  [2026-12-24 14:35:21.553][WARN] warn user=42 fields=map[user_id:42]
回执收到本次写入 1 条日志:
  [2026-12-24 14:35:21.570][ERROR] closed flush fields=map[]
```

## 框架集成

Gin、Fiber、GORM 适配器都是可选子包：只有真正 `import` 时才会把对应框架编译进二进制。

### Gin

```go
import "github.com/phrynus/plog/ploggin"

r := gin.New()
r.Use(ploggin.Log(myLog), ploggin.Recovery(myLog))

// 使用默认日志器
r.Use(ploggin.Log(plog.Default()), ploggin.Recovery(plog.Default()))
```

### Fiber

```go
import "github.com/phrynus/plog/plogfiber"

app := fiber.New()
app.Use(plogfiber.Log(myLog), plogfiber.Recovery(myLog))

// 使用默认日志器
app.Use(plogfiber.Log(plog.Default()), plogfiber.Recovery(plog.Default()))
```

### GORM

```go
import "github.com/phrynus/plog/ploggorm"

db, _ := gorm.Open(sqlite.Open("test.db"), &gorm.Config{
	Logger: ploggorm.New(myLog), // 也可以使用 ploggorm.New(plog.Default())
})
```

`ploggorm.Logger` 的字段可在创建后调整：

```go
lg := ploggorm.New(myLog)
lg.SlowThreshold = 500 * time.Millisecond
lg.IgnoreRecordNotFoundError = false
db, _ := gorm.Open(dialector, &gorm.Config{Logger: lg})
```

传入 `nil` 日志器时，适配器会自动回退到 `plog.Default()`。

## 使用提示

- 用 `plog.New` 创建的日志器，程序退出前应调用 `Close()`，确保文件缓冲和回执都完成刷新。
- `Sub`、`WithFields` 派生的日志器不需要单独关闭，关闭父日志器即可。
- 需要立即刷新当前日志时调用 `Flush()`。
- `Sink.Write` 和 `Receipt` 都在后台写入协程中执行，回调要尽量轻量且不要阻塞。
- 核心包只依赖标准库；不需要框架集成时，不会引入 Gin、Fiber、GORM 及其依赖。
