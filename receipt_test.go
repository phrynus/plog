package plog_test

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/phrynus/plog"
)

type receiptCollector struct {
	mu      sync.Mutex
	batches [][]plog.Record
}

func (c *receiptCollector) handle(records []plog.Record) {
	c.mu.Lock()
	defer c.mu.Unlock()
	batch := make([]plog.Record, len(records))
	copy(batch, records)
	c.batches = append(c.batches, batch)
}

func (c *receiptCollector) snapshot() [][]plog.Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([][]plog.Record, len(c.batches))
	copy(out, c.batches)
	return out
}

func TestReceiptOnWrite(t *testing.T) {
	l, err := plog.New(plog.Config{
		Filename:    filepath.Join(t.TempDir(), "app.log"),
		StdoutLevel: plog.LevelNone,
		Tag:         "MAIN",
		BufferSize:  16,
	})
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	defer l.Close()

	collector := &receiptCollector{}
	l.AttachReceipt(collector.handle)

	l.Info("first")
	l.WithFields(map[string]any{"user_id": 7}).Warnf("second %d", 2)
	l.Flush()

	batches := collector.snapshot()
	if len(batches) != 1 {
		t.Fatalf("Flush 后收到 %d 个回执批次，期望 1 个", len(batches))
	}
	if len(batches[0]) != 2 {
		t.Fatalf("首个回执批次有 %d 条记录，期望 2 条", len(batches[0]))
	}
	if batches[0][0].Level != plog.LevelInfo || batches[0][0].Message != "first" || batches[0][0].Tag != "MAIN" {
		t.Fatalf("第一条回执记录不匹配: %+v", batches[0][0])
	}
	if batches[0][1].Level != plog.LevelWarn || batches[0][1].Message != "second 2" {
		t.Fatalf("第二条回执记录不匹配: %+v", batches[0][1])
	}
	if got := batches[0][1].Fields["user_id"]; got != 7 {
		t.Fatalf("Fields[user_id] = %v, 期望 7", got)
	}

	l.Error("third")
	if err := l.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	batches = collector.snapshot()
	if len(batches) != 2 {
		t.Fatalf("Close 后共有 %d 个回执批次，期望 2 个", len(batches))
	}
	if len(batches[1]) != 1 || batches[1][0].Level != plog.LevelError || batches[1][0].Message != "third" {
		t.Fatalf("第二轮回执记录不匹配: %+v", batches[1])
	}
}

func TestReceiptFromConfigAndClear(t *testing.T) {
	collector := &receiptCollector{}
	l, err := plog.New(plog.Config{
		Filename:    filepath.Join(t.TempDir(), "app.log"),
		StdoutLevel: plog.LevelNone,
		BufferSize:  16,
		Receipt:     collector.handle,
	})
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	defer l.Close()

	l.Info("from config")
	l.Flush()

	l.AttachReceipt(nil)
	l.Info("after clear")
	l.Flush()
	if err := l.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	batches := collector.snapshot()
	if len(batches) != 1 || len(batches[0]) != 1 || batches[0][0].Message != "from config" {
		t.Fatalf("清除回执后的批次异常: %+v", batches)
	}
}

func TestReceiptSharedAcrossDerivedLoggers(t *testing.T) {
	l, err := plog.New(plog.Config{
		Filename:    filepath.Join(t.TempDir(), "app.log"),
		StdoutLevel: plog.LevelNone,
		BufferSize:  16,
	})
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}

	collector := &receiptCollector{}
	// 先派生日志器再挂载回执，派生日志器也应共享同一个回执。
	sub := l.Sub("SUB")
	derived := l.WithFields(map[string]any{"k": "v"})
	l.AttachReceipt(collector.handle)

	sub.Info("from sub")
	derived.Warn("from fields")
	l.Flush()

	batches := collector.snapshot()
	if len(batches) != 1 || len(batches[0]) != 2 {
		t.Fatalf("派生日志器回执批次异常: %+v", batches)
	}
	if batches[0][0].Tag != "SUB" || batches[0][0].Message != "from sub" {
		t.Fatalf("Sub 日志回执不匹配: %+v", batches[0][0])
	}
	if batches[0][1].Tag != "MAIN" || batches[0][1].Message != "from fields" {
		t.Fatalf("WithFields 日志回执不匹配: %+v", batches[0][1])
	}
	if got := batches[0][1].Fields["k"]; got != "v" {
		t.Fatalf("Fields[k] = %v, 期望 v", got)
	}

	l.AttachReceipt(nil)
	sub.Warn("after clear")
	l.Flush()
	if got := collector.snapshot(); len(got) != 1 {
		t.Fatalf("清除回执后不应再收到批次，实际 %d 个", len(got))
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
}
