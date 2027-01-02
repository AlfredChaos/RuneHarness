package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

func openPushStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// 同一 tenant+token 重复注册幂等：只留一行；不同租户互不可见。
func TestUpsertPushDeviceIdempotent(t *testing.T) {
	s := openPushStore(t)
	ctx := context.Background()
	tok := "ExponentPushToken[abc123]"
	for range 3 {
		if err := s.UpsertPushDevice(ctx, "t1", "android", tok); err != nil {
			t.Fatalf("upsert: %v", err)
		}
	}
	got, err := s.ListPushTokens(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != tok {
		t.Fatalf("tokens after repeat upsert = %v, want [%s]", got, tok)
	}
	other, err := s.ListPushTokens(ctx, "t2")
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("other tenant tokens = %v, want empty", other)
	}
}

// 一租户多设备：按最近更新时间倒序返回；删除只影响指定租户/ token。
func TestPushDevicesMultipleAndDelete(t *testing.T) {
	s := openPushStore(t)
	ctx := context.Background()
	for _, tok := range []string{"tok-a", "tok-b"} {
		if err := s.UpsertPushDevice(ctx, "t1", "android", tok); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.UpsertPushDevice(ctx, "t2", "android", "tok-a"); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListPushTokens(ctx, "t1")
	if err != nil || len(got) != 2 {
		t.Fatalf("t1 tokens = %v err=%v, want 2", got, err)
	}
	if err := s.DeletePushDevice(ctx, "t1", "tok-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePushDevice(ctx, "t1", "tok-a"); err != nil {
		t.Fatalf("delete must be idempotent: %v", err)
	}
	got, _ = s.ListPushTokens(ctx, "t1")
	if len(got) != 1 || got[0] != "tok-b" {
		t.Fatalf("t1 tokens after delete = %v, want [tok-b]", got)
	}
	got, _ = s.ListPushTokens(ctx, "t2")
	if len(got) != 1 || got[0] != "tok-a" {
		t.Fatalf("t2 token must survive t1 delete, got %v", got)
	}
}
