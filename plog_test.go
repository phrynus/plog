package plog

import (
	"bytes"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func TestInt(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want Level
	}{
		{"全小写", "debug", LevelDebug},
		{"首字母大写", "Debug", LevelDebug},
		{"全大写", "DEBUG", LevelDebug},
		{"混合大小写", "wArN", LevelWarn},
		{"前后空白", "  info  ", LevelInfo},
		{"大写错误级别", "Error", LevelError},
		{"关闭级别", "NONE", LevelNone},
		{"空字符串", "", LevelNone},
		{"未知名称", "verbose", LevelNone},
		{"近似名称", "WARNING", LevelNone},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Int(tt.in); got != tt.want {
				t.Fatalf("Int(%q) = %d, 期望 %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestLevelStringRoundTrip(t *testing.T) {
	for lvl := LevelDebug; lvl <= LevelNone; lvl++ {
		if got := Int(lvl.String()); got != lvl {
			t.Fatalf("Int(%q) = %d, 期望 %d", lvl.String(), got, lvl)
		}
	}
}

func TestNewRequiresFilename(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("Filename 为空时应返回错误")
	}
}

func TestConcurrentLogAndClose(t *testing.T) {
	l, err := New(Config{
		Filename:    filepath.Join(t.TempDir(), "app.log"),
		StdoutLevel: LevelNone,
		BufferSize:  8,
	})
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	sub := l.Sub("SUB")

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 200; j++ {
				l.Info("concurrent")
			}
		}()
	}
	close(start)
	if err := l.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	wg.Wait()

	// 关闭后通过派生日志器写入、Flush 及重复 Close 均不应 panic。
	sub.Warn("after close")
	l.Flush()
	if err := l.Close(); err != nil {
		t.Fatalf("重复 Close 失败: %v", err)
	}
}

func TestAppendIntBounds(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	tests := []struct {
		v    int
		want string
	}{
		{0, "0"},
		{1, "1"},
		{-1, "-1"},
		{123, "123"},
		{-123, "-123"},
		{maxInt, strconv.Itoa(maxInt)},
		{-maxInt - 1, strconv.Itoa(-maxInt - 1)},
	}
	for _, tt := range tests {
		var b bytes.Buffer
		appendInt(&b, tt.v, 0)
		if got := b.String(); got != tt.want {
			t.Fatalf("appendInt(%d) = %q, 期望 %q", tt.v, got, tt.want)
		}
	}
}
