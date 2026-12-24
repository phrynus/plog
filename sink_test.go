package plog_test

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/phrynus/plog"
)

type collectSink struct {
	mu      sync.Mutex
	records []plog.Record
	closed  bool
}

func (s *collectSink) Write(rec plog.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
	return nil
}

func (s *collectSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func (s *collectSink) snapshot() ([]plog.Record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]plog.Record, len(s.records))
	copy(out, s.records)
	return out, s.closed
}

func TestSinkWithFieldsAndSub(t *testing.T) {
	l, err := plog.New(plog.Config{
		Filename:    filepath.Join(t.TempDir(), "app.log"),
		StdoutLevel: plog.LevelNone,
		BufferSize:  64,
	})
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}

	sink := &collectSink{}
	l.AddSink(sink)

	fields := map[string]any{"user_id": 42, "trace": "abc"}
	l.WithFields(fields).Info("hello")
	fields["user_id"] = 99 // 修改原 map 不应影响已创建的派生日志器

	l.WithField("k", "v").Sub("SUB").Warnf("warn %d", 7)

	if err := l.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	recs, closed := sink.snapshot()
	if !closed {
		t.Fatal("Log.Close 未调用 Sink.Close")
	}
	if len(recs) != 2 {
		t.Fatalf("收到 %d 条记录，期望 2 条", len(recs))
	}

	r1 := recs[0]
	if r1.Level != plog.LevelInfo {
		t.Fatalf("Level = %v, 期望 INFO", r1.Level)
	}
	if r1.Tag != "MAIN" {
		t.Fatalf("Tag = %q, 期望 MAIN", r1.Tag)
	}
	if r1.Message != "hello" {
		t.Fatalf("Message = %q, 期望 hello", r1.Message)
	}
	if r1.File == "" || r1.Line == 0 {
		t.Fatalf("调用位置缺失: file=%q line=%d", r1.File, r1.Line)
	}
	if got := r1.Fields["user_id"]; got != 42 {
		t.Fatalf("Fields[user_id] = %v, 期望 42（应复制传入 map）", got)
	}
	if got := r1.Fields["trace"]; got != "abc" {
		t.Fatalf("Fields[trace] = %v, 期望 abc", got)
	}

	r2 := recs[1]
	if r2.Level != plog.LevelWarn {
		t.Fatalf("Level = %v, 期望 WARN", r2.Level)
	}
	if r2.Tag != "SUB" {
		t.Fatalf("Tag = %q, 期望 SUB", r2.Tag)
	}
	if r2.Message != "warn 7" {
		t.Fatalf("Message = %q, 期望 warn 7", r2.Message)
	}
	if got := r2.Fields["k"]; got != "v" {
		t.Fatalf("Fields[k] = %v, 期望 v（Sub 应继承字段）", got)
	}
	if _, ok := r2.Fields["user_id"]; ok {
		t.Fatalf("Sub 不应继承父链之外的字段: %v", r2.Fields)
	}
}

func TestWithFieldsMerge(t *testing.T) {
	l, err := plog.New(plog.Config{
		Filename:    filepath.Join(t.TempDir(), "app.log"),
		StdoutLevel: plog.LevelNone,
		BufferSize:  16,
	})
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	sink := &collectSink{}
	l.AddSink(sink)

	l.WithFields(map[string]any{"a": 1, "b": 2}).
		WithFields(map[string]any{"b": 3, "c": 4}).
		Error("merged")

	if err := l.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	recs, _ := sink.snapshot()
	if len(recs) != 1 {
		t.Fatalf("收到 %d 条记录，期望 1 条", len(recs))
	}
	got := recs[0].Fields
	if got["a"] != 1 || got["b"] != 3 || got["c"] != 4 {
		t.Fatalf("合并结果错误: %v", got)
	}
}
