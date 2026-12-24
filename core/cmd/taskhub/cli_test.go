package main

import (
	"testing"
)

// TestParseArgsInterleavesFlagsAndPositionals 覆盖 `taskhub claim T01 --session x` 这类混排写法，
// 也保证布尔 flag 不会吞掉后面的位置参数。
func TestParseArgsInterleavesFlagsAndPositionals(t *testing.T) {
	fs := newCommand("claim")
	executor := fs.String("executor", "", "执行器")
	session := fs.String("session", "", "会话")
	pos, err := parseArgs(fs, []string{"G001-T01", "--executor", "tester", "--session", "sess-1"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(pos) != 1 || pos[0] != "G001-T01" {
		t.Fatalf("unexpected positionals: %v", pos)
	}
	if *executor != "tester" || *session != "sess-1" {
		t.Fatalf("flags not parsed: executor=%q session=%q", *executor, *session)
	}

	boolFS := newCommand("ui")
	open := boolFS.Bool("open", false, "打开浏览器")
	pos, err = parseArgs(boolFS, []string{"--open", "extra"})
	if err != nil {
		t.Fatalf("parse bool: %v", err)
	}
	if !*open {
		t.Fatal("--open should be true")
	}
	if len(pos) != 1 || pos[0] != "extra" {
		t.Fatalf("bool flag swallowed the positional: %v", pos)
	}
}

// TestRunRejectsUnknownCommand 覆盖未知子命令必须返回用法错误码，而不是静默成功。
func TestRunRejectsUnknownCommand(t *testing.T) {
	if code := run([]string{"definitely-not-a-command"}); code != exitUsage {
		t.Fatalf("unknown command should return %d, got %d", exitUsage, code)
	}
	if code := run(nil); code != exitUsage {
		t.Fatalf("no arguments should return %d, got %d", exitUsage, code)
	}
}

// TestSplitCSV 覆盖 --files / --commands 的逗号解析。
func TestSplitCSV(t *testing.T) {
	got := splitCSV("a.go, b.go ,, c.go")
	if len(got) != 3 || got[0] != "a.go" || got[1] != "b.go" || got[2] != "c.go" {
		t.Fatalf("unexpected split: %v", got)
	}
	if len(splitCSV("")) != 0 {
		t.Fatal("empty csv should yield no entries")
	}
}
