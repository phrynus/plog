package main

import (
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/phrynus/plog"
)

func main() {
	logPath := "app.log"
	if _, file, _, ok := runtime.Caller(0); ok {
		logPath = filepath.Join(filepath.Dir(file), "app.log")
	}

	l, err := plog.New(plog.Config{
		Filename:    logPath,
		StdoutLevel: plog.LevelNone,
		Tag:         "DEMO",
		BufferSize:  64,
	})
	if err != nil {
		panic(err)
	}

	// 回执默认是空的；可在初始化时通过 Config.Receipt 设置，
	// 也可在运行时像这里一样额外挂载。
	l.AttachReceipt(func(records []plog.Record) {
		fmt.Printf("回执收到本次写入 %d 条日志:\n", len(records))
		for _, rec := range records {
			fmt.Printf("  [%s][%s] %s fields=%v\n",
				rec.Time.Format("2006-01-02 15:04:05.000"),
				rec.Level.String(),
				rec.Message,
				rec.Fields,
			)
		}
	})

	l.Info("hello receipt")
	l.WithFields(map[string]any{"user_id": 42}).Warnf("warn user=%d", 42)
	l.Flush() // 立即写入文件并触发回执

	l.Error("closed flush")
	if err := l.Close(); err != nil {
		panic(err)
	}
}
