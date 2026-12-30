package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type okTool struct{}

func (okTool) Spec() Spec { return Spec{Name: "ok"} }
func (okTool) Run(context.Context, json.RawMessage) (string, error) {
	return "fine", nil
}

type failTool struct{}

func (failTool) Spec() Spec { return Spec{Name: "fail"} }
func (failTool) Run(context.Context, json.RawMessage) (string, error) {
	return "", errors.New("nope")
}

type panicTool struct{}

func (panicTool) Spec() Spec { return Spec{Name: "panics"} }
func (panicTool) Run(context.Context, json.RawMessage) (string, error) {
	panic("kaboom")
}

// Call 必须把成功与失败区分开：IsError 是给 hook/UI 的结构化标记，
// "error:" 前缀是给模型的文本约定，两者要同时成立。
func TestCallMarksIsError(t *testing.T) {
	reg := NewRegistry(okTool{}, failTool{}, panicTool{})
	cases := []struct {
		name   string
		isErr  bool
		prefix bool
	}{
		{"ok", false, false},
		{"fail", true, true},
		{"panics", true, true},
		{"missing", true, true},
	}
	for _, c := range cases {
		res := reg.Call(context.Background(), c.name, json.RawMessage(`{}`))
		if res.IsError != c.isErr {
			t.Fatalf("Call(%q).IsError = %v, want %v", c.name, res.IsError, c.isErr)
		}
		if strings.HasPrefix(res.Output, "error:") != c.prefix {
			t.Fatalf("Call(%q).Output = %q, error-prefix mismatch", c.name, res.Output)
		}
	}
}

// timeout_seconds 应让长命令在指定时间被 kill。
func TestRunCommandTimeoutSeconds(t *testing.T) {
	start := time.Now()
	out, err := RunCommand{}.Run(scopedCtx(t.TempDir()),
		json.RawMessage(`{"command":"sleep 5","timeout_seconds":1}`))
	if err != nil {
		t.Fatalf("Run error = %v（超时是输出里的 exit error，不是 Go error）", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("took %v, timeout_seconds=1 not applied", elapsed)
	}
	if !strings.Contains(out, "exit error") {
		t.Fatalf("out = %q, want killed-command exit error", out)
	}
}

// 超时必须杀掉整个进程组：sh 留下的 sleep 子进程不能继续占着 stdout，
// 也不能在超时后继续存活。
func TestRunCommandTimeoutKillsChildProcess(t *testing.T) {
	ws := t.TempDir()
	pidFile := filepath.Join(ws, "child.pid")
	start := time.Now()
	out, err := RunCommand{}.Run(scopedCtx(ws),
		json.RawMessage(`{"command":"sleep 8 & echo $! > child.pid; wait","timeout_seconds":1}`))
	if err != nil {
		t.Fatalf("Run error = %v（超时是输出里的 exit error，不是 Go error）", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("took %v, timeout did not stop the child holding stdout", elapsed)
	}
	if !strings.Contains(out, "exit error") {
		t.Fatalf("out = %q, want killed-command exit error", out)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("child pid file: %v", err)
	}
	var childPid int
	if _, err := fmt.Sscanf(string(data), "%d", &childPid); err != nil || childPid <= 0 {
		t.Fatalf("child pid = %q", data)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(childPid, 0); err != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("child process %d still alive after timeout", childPid)
}

// 省略与越界的 timeout_seconds 都回落到默认值/上限，命令正常跑完。
func TestRunCommandTimeoutFallback(t *testing.T) {
	for _, raw := range []string{
		`{"command":"echo hi"}`,
		`{"command":"echo hi","timeout_seconds":0}`,
		`{"command":"echo hi","timeout_seconds":9999}`,
	} {
		out, err := RunCommand{}.Run(scopedCtx(t.TempDir()), json.RawMessage(raw))
		if err != nil {
			t.Fatalf("Run(%s) error = %v", raw, err)
		}
		if !strings.Contains(out, "hi") {
			t.Fatalf("Run(%s) out = %q, want 'hi'", raw, out)
		}
	}
}

// fakeSpawner 记录 Spawn 入参并返回固定任务句柄。
type fakeSpawner struct {
	in BGSpawn
}

func (f *fakeSpawner) Spawn(_ context.Context, in BGSpawn) (BGTask, error) {
	f.in = in
	return BGTask{ID: "bg1", OutputPath: "/tmp/x/bg1.output"}, nil
}

// run_in_background 改走 BG 通道：不等待命令，返回任务 id 与输出路径。
func TestRunCommandBackground(t *testing.T) {
	sp := &fakeSpawner{}
	out, err := RunCommand{BG: sp}.Run(scopedCtx(t.TempDir()),
		json.RawMessage(`{"command":"go build ./...","run_in_background":true,"description":"build"}`))
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if sp.in.Command != "go build ./..." || sp.in.Description != "build" {
		t.Fatalf("spawn input = %+v", sp.in)
	}
	if sp.in.Timeout != bgCmdTimeout {
		t.Fatalf("default bg timeout = %v, want %v", sp.in.Timeout, bgCmdTimeout)
	}
	for _, want := range []string{"bg1", "/tmp/x/bg1.output", "notified"} {
		if !strings.Contains(out, want) {
			t.Fatalf("out = %q, want %q", out, want)
		}
	}
}

// 未装配 BG 时 run_in_background 显式报错而不是静默前台跑。
func TestRunCommandBackgroundUnconfigured(t *testing.T) {
	_, err := RunCommand{}.Run(scopedCtx(t.TempDir()),
		json.RawMessage(`{"command":"true","run_in_background":true}`))
	if err == nil {
		t.Fatal("want error when BG is nil")
	}
}
