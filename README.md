# plog

简单轻量的 Go 日志库。支持文件输出、控制台彩色输出、按大小轮转与 gzip 压缩、异步写入、结构化字段与自定义 Sink，并提供 Gin / Fiber / GORM 可选适配子包与数据库日志子包。

## 特性

- 四级日志：`DEBUG` / `INFO` / `WARN` / `ERROR`
- 异步写入，格式化零额外字符串分配
- 按大小自动轮转，可选 gzip 压缩与过期备份清理
- 控制台 ANSI 彩色输出
- `Sub()` 子日志器，按 tag 区分模块
- `WithFields()` 结构化字段，`AddSink()` 扩展输出端（数据库、队列等）
- `plogdb` 数据库日志子包：支持 MySQL / PostgreSQL / SQLite / SQL Server，自动识别方言，可自定义表名、列名与额外字段
- 包级快捷函数，零配置即用
- **核心包零第三方依赖**，Web 框架适配器与数据库子包按需引入（不引入则不占体积）

## 安装

```
go get github.com/phrynus/plog
```

## 快速开始

```go
package plog

import "github.com/phrynus/plog"

func main() {
	defer plog.Close()
	plog.Info("hello plog")
	plog.Warnf("user %d not found", 42)
}
```

## 默认配置

使用包级快捷函数前，可用 `SetDefault` 自定义默认日志器（必须在首次调用前设置，推荐放在 `init()` 中）。

```go
func init() {
	plog.SetDefault(plog.Config{
		Filename:    "app.log",       // 日志文件路径（必填）
		MaxSize:     50 << 20,        // 单个文件最大 50MB，超过自动轮转
		MinLevel:    plog.LevelDebug, // 最低记录级别 Debug
		StdoutLevel: 1,               // 控制台输出最低级别 Info
		Color:       true,            // 控制台 ANSI 彩色
		FileLine:    true,            // 记录调用位置 file:line
		Tag:         "MAIN",          // 日志标识符
		BufferSize:  4096,            // 异步缓冲大小
		Compress:    true,            // 轮转后 gzip 压缩
		MaxBackups:  5,               // 保留的压缩备份数
	})
}
```

## 自定义配置

```go
l, _ := plog.New(plog.Config{
	Filename:    "app.log",       // 日志文件路径（必填）
	MaxSize:     50 << 20,        // 单个文件最大 50MB，超过自动轮转
	MinLevel:    plog.LevelDebug, // 最低记录级别 Debug
	StdoutLevel: 1,               // 控制台输出最低级别 Info
	Color:       true,            // 控制台 ANSI 彩色
	FileLine:    true,            // 记录调用位置 file:line
	Tag:         "MAIN",          // 日志标识符
	BufferSize:  4096,            // 异步缓冲大小
	Compress:    true,            // 轮转后 gzip 压缩
	MaxBackups:  5,               // 保留的压缩备份数
})
defer l.Close()
l.Error("something went wrong")
```

| 字段          | 默认值  | 说明                                  |
| ------------- | ------- | ------------------------------------- |
| `Filename`    | —       | 日志文件路径（必填），目录自动创建    |
| `MaxSize`     | 50MB    | 单个文件超过后自动轮转                |
| `MinLevel`    | `DEBUG` | 低于该级别的日志被丢弃                |
| `StdoutLevel` | `INFO`  | 控制台输出最低级别，`NONE` 关闭控制台 |
| `Color`       | `true`  | 控制台 ANSI 彩色输出                  |
| `FileLine`    | `true`  | 在日志中记录调用位置                  |
| `Tag`         | `MAIN`  | 日志标识符，出现在 `[TAG]`            |
| `BufferSize`  | 4096    | 异步缓冲大小，满时丢弃兜底            |
| `Compress`    | `false` | 轮转后是否 gzip 压缩旧文件            |
| `MaxBackups`  | 5       | 保留的压缩备份数量                    |

## 级别名称转换

`plog.Int` 把级别名称转成 `Level`，大小写不敏感（`debug` / `Debug` / `DEBUG` 等价），
名称前后空白会被忽略，无法识别时返回 `LevelNone`（`4`），即关闭输出。
常用于从配置或环境变量读取级别：

```go
// 无法识别的名称返回 LevelNone，不会输出任何日志
cfg.MinLevel = plog.Int(os.Getenv("LOG_LEVEL"))

plog.Int("debug") // LevelDebug
plog.Int("Warn")  // LevelWarn
plog.Int("NONE")  // LevelNone
plog.Int("???")   // LevelNone
```

## 模块子日志器

```go
// 子日志器与父日志器写同一文件、共享异步通道，只有 tag 不同。
db := l.Sub("DB")
db.Debugf("query: %s", sql)
```

子日志器默认继承父日志器的全部配置，可用 `SubOption` 覆盖：

```go
// 例如让这个子日志器不记录 file:line
trace := l.Sub("TRACE", plog.WithFileLine(false))
```

## 结构化字段与扩展输出

`WithFields` 派生一个附带结构化字段的日志器（共享底层文件与异步通道），字段通过 `plog.Record` 传给 `Sink`；`AddSink` 可注册任意输出端，`Close` 会自动调用实现了 `plog.SinkCloser` 的 `Sink.Close`。

```go
l.WithFields(map[string]any{"user_id": 42, "trace_id": "abc"}).Info("user login")
```

自定义 Sink：

```go
type mySink struct{}

func (mySink) Write(rec plog.Record) error {
	// rec.Time / rec.Level / rec.Tag / rec.Message / rec.File / rec.Line / rec.Fields
	return nil
}

func (mySink) Close() error { return nil }

l.AddSink(mySink{})
```

## 数据库日志（plogdb）

`plogdb` 是可选子包，只依赖标准库 `database/sql` 与 `plog` 核心，不绑定数据库驱动：传入自己的 `*sql.DB` 即可与 MySQL、PostgreSQL、SQLite、SQL Server 等任意 `database/sql` 驱动配合。

```go
import (
	"github.com/phrynus/plog"
	"github.com/phrynus/plog/plogdb"
)

w, err := plogdb.New(db) // 自动识别方言并自动建表
if err != nil {
	panic(err)
}
l.AddSink(w) // 或 plogdb.Attach(l, db)
```

默认表名为 `plog`，默认列：`id`（自增主键）、`created_at`、`level`、`tag`、`message`、`file`、`line`。
写入异步批量执行（默认每批 100 条 / 每 1s 刷新），`l.Close()` 会自动刷新队列并关闭 Writer；Writer 不会关闭传入的 `*sql.DB`。

自定义表名、列名与额外字段：

```go
w, err := plogdb.New(db,
	plogdb.WithTable("audit.logs"),               // 支持 schema.table
	plogdb.WithDialect(plogdb.PostgresDialect{}), // 不指定则自动识别
	plogdb.WithColumns(plogdb.Columns{
		Time:    "ts",
		Level:   "-", // "-" 表示不写入该列
		Tag:     "source",
		Message: "msg",
		File:    "-",
		Line:    "-",
	}),
	plogdb.WithField(plogdb.Field{
		Name:  "user_id",
		Type:  plogdb.TypeBigInt,
		Value: plogdb.FromFields("user_id"), // 从 WithFields 的字段取值
	}),
	plogdb.WithField(plogdb.Field{
		Name:  "kind",
		Type:  plogdb.TypeString,
		Value: func(plog.Record) any { return "audit" },
	}),
	plogdb.WithBatchSize(200),
	plogdb.WithFlushInterval(2*time.Second),
)
```

主要选项：

| 选项 | 说明 |
| ---- | ---- |
| `WithTable` | 表名（可含 schema），默认 `plog` |
| `WithDialect` | 指定方言；默认按 `*sql.DB` 驱动类型自动识别 |
| `WithColumns` | 自定义内置字段列名，`"-"` 关闭某列 |
| `WithField` / `WithFields` | 追加自定义列，可传 `Type` / `SQLType` / `Value` |
| `WithAutoMigrate` | 是否自动建表，默认 `true` |
| `WithBatchSize` / `WithFlushInterval` | 批量行数与最大刷新间隔 |
| `WithBufferSize` / `WithBlockOnFull` | 异步队列容量与满队列策略（默认丢弃，`Dropped()` 查看计数） |
| `WithWriteTimeout` / `WithRetry` | 单次写入超时与失败重试 |
| `WithSyncMode` | 同步直接写库（不经队列与批合并） |
| `WithFilter` / `WithOnError` | 记录过滤与错误回调 |

内置方言：`MySQLDialect`、`PostgresDialect`、`SQLiteDialect`、`SQLServerDialect`；也可用 `plogdb.DialectByName("mysql")` 获取，或实现 `plogdb.Dialect` 接口再通过 `WithDialect` 传入自定义方言。

## 框架集成

Gin / Fiber / GORM 适配器都是**可选子包**：只有真正 `import` 时才会把对应框架编译进二进制。
只写文件日志的项目不会再被拖入 Web 框架全家桶。

**Gin**（`github.com/phrynus/plog/ploggin`）

```go
import "github.com/phrynus/plog/ploggin"

r := gin.New()
r.Use(ploggin.Log(myLog), ploggin.Recovery(myLog))

// 使用包级默认日志器：
r.Use(ploggin.Log(plog.Default()), ploggin.Recovery(plog.Default()))
```

**Fiber**（`github.com/phrynus/plog/plogfiber`）

```go
import "github.com/phrynus/plog/plogfiber"

app := fiber.New()
app.Use(plogfiber.Log(myLog), plogfiber.Recovery(myLog))

// 使用包级默认日志器：
app.Use(plogfiber.Log(plog.Default()), plogfiber.Recovery(plog.Default()))
```

**GORM**（`github.com/phrynus/plog/ploggorm`）

```go
import "github.com/phrynus/plog/ploggorm"

db, _ := gorm.Open(sqlite.Open("test.db"), &gorm.Config{
	Logger: ploggorm.New(myLog), // 或 ploggorm.New(plog.Default())
})
```

`ploggorm.Logger` 的字段可直接调整：

```go
lg := ploggorm.New(myLog)
lg.SlowThreshold = 500 * time.Millisecond
lg.IgnoreRecordNotFoundError = false
db, _ := gorm.Open(dialector, &gorm.Config{Logger: lg})
```
