package main

import (
	"context"
	"path/filepath"
	"testing"

	"runeharness/internal/cron"
	"runeharness/internal/session/sqlite"
)

// cron 到点后 notify outbox 不得再写入 kind=cron 事件；非 cron 通知仍可写。
func TestCronFireDoesNotWriteOutbox(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.PushNotification(context.Background(), "local", "bear", "熊有话想说", "晚上记得休息"); err != nil {
		t.Fatal(err)
	}

	var fired []cron.Event
	handler := cronFireHandler("local", func(ev cron.Event) { fired = append(fired, ev) })
	handler(cron.Event{Task: cron.Task{ID: "job1", Prompt: "找我聊两句", Tenant: "local", ChatID: "main"}})

	rows, err := db.ListNotifications(context.Background(), "local")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range rows {
		if n.Kind == "cron" {
			t.Fatalf("cron fire must not write outbox: %+v", rows)
		}
	}
	if len(rows) != 1 || rows[0].Kind != "bear" {
		t.Fatalf("non-cron notification should remain: %+v", rows)
	}
	if len(fired) != 1 || fired[0].Task.Prompt != "找我聊两句" {
		t.Fatalf("fire handler should dispatch the event, got %+v", fired)
	}
}
