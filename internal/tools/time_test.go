package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// get_current_time 缺省时区是用户时区 Asia/Shanghai，不受容器 TZ=UTC 影响。
func TestCurrentTimeDefaultsToUserTimezone(t *testing.T) {
	t.Setenv("RUNE_TZ", "")
	out, err := CurrentTime{}.Run(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out, "+08:00") {
		t.Fatalf("default get_current_time = %q, want +08:00 offset", out)
	}
	ts, err := time.Parse(time.RFC3339, out)
	if err != nil {
		t.Fatalf("not RFC3339: %q: %v", out, err)
	}
	if _, off := ts.Zone(); off != 8*3600 {
		t.Fatalf("offset = %d, want 28800", off)
	}
}

// RUNE_TZ 覆盖默认时区；显式 timezone 参数优先于配置，非法时区报错。
func TestCurrentTimeTimezoneOverrides(t *testing.T) {
	t.Setenv("RUNE_TZ", "Asia/Tokyo")
	out, err := CurrentTime{}.Run(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out, "+09:00") {
		t.Fatalf("RUNE_TZ override = %q, want +09:00", out)
	}
	out, err = CurrentTime{}.Run(context.Background(), json.RawMessage(`{"timezone":"Asia/Shanghai"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out, "+08:00") {
		t.Fatalf("explicit timezone = %q, want +08:00", out)
	}
	if _, err := (CurrentTime{}).Run(context.Background(), json.RawMessage(`{"timezone":"Mars/Base"}`)); err == nil {
		t.Fatal("invalid timezone should error")
	}
}
