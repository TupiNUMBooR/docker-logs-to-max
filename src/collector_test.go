package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func testQueue(t *testing.T, limit int) *queue {
	t.Helper()
	q := &queue{dir: t.TempDir(), maxChars: limit}
	for _, name := range []string{"debug", "error", "alert"} {
		if err := os.Mkdir(filepath.Join(q.dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return q
}

func queued(t *testing.T, q *queue, name string) []string {
	t.Helper()
	dir := filepath.Join(q.dir, name)
	var bodies []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		bodies = append(bodies, string(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return bodies
}

func TestCollector(t *testing.T) {
	q := testQueue(t, 3500)
	c := collector{
		config: config{maxChars: q.maxChars, beforeLines: 2, batch: time.Minute, incident: time.Second},
		queue:  q, work: t.TempDir(), self: "full-self-id",
	}
	now := time.Now()
	for _, line := range []record{
		{"full-self-id", "collector", "[ERROR] self error"},
		{"other", "worker", "first"}, {"other", "worker", "second"},
		{"other", "worker", "[WARN] slow"}, {"another", "another", "[ERROR] failed"},
		{"other", "worker", "[ALERT] now"}, {"other", "worker", "[SUCCESS] done"},
		{"other", "worker", "after"},
	} {
		if err := c.handle(line, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.flushDue(now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, want := queued(t, q, "error"), []string{
		"📋 Logs before error\n[worker] second\n[worker] [WARN] slow\n📋 Logs before error",
		"🔴 Error\n[another] [ERROR] failed\n[worker] [ALERT] now\n[worker] [SUCCESS] done\n[worker] after\n🔴 Error",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("error queue = %q, want %q", got, want)
	}
	paths := q.pending("error", false)
	if len(paths) != 2 || filepath.Dir(paths[0]) != filepath.Dir(paths[1]) {
		t.Fatalf("context and error must share a batch: %v", paths)
	}
	if got, want := queued(t, q, "alert"), []string{"🔔 ALERT\n[worker] [ALERT] now"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("alert queue = %q, want %q", got, want)
	}
	if got := queued(t, q, "debug"); len(got) != 0 {
		t.Fatalf("DEBUG flushed before its deadline: %q", got)
	}
	if err := c.flushDue(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, want := queued(t, q, "alert"), []string{"🔔 ALERT\n[worker] [ALERT] now", "✅ SUCCESS\n[worker] [SUCCESS] done"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("alert queue = %q, want %q", got, want)
	}
	if got := queued(t, q, "debug"); len(got) != 1 || !strings.Contains(got[0], "[collector] [ERROR] self error") || !strings.Contains(got[0], "[worker] [ALERT] now") {
		t.Fatalf("debug queue = %q", got)
	}
}

func TestLongEscapedMessage(t *testing.T) {
	q := testQueue(t, 150)
	body := strings.Repeat("🧪<&>кириллица", 200)
	if err := q.add("debug", body); err != nil {
		t.Fatal(err)
	}
	parts := queued(t, q, "debug")
	for _, part := range parts {
		if !utf8.ValidString(part) || utf8.RuneCountInString(escapeHTML.Replace(part))+11 > q.maxChars {
			t.Fatalf("invalid chunk %q", part)
		}
	}
	if strings.Join(parts, "") != body {
		t.Fatal("queued parts did not preserve the body")
	}
}

func TestLongIncidentKeepsTwoMessages(t *testing.T) {
	q := testQueue(t, 100)
	if err := q.addIncident(strings.Repeat("<&>", 100), strings.NewReader("[worker] [ERROR] failure\n"+strings.Repeat("<&>", 100))); err != nil {
		t.Fatal(err)
	}
	parts := queued(t, q, "error")
	if len(parts) != 2 || !strings.HasPrefix(parts[1], "🔴 Error\n[worker] [ERROR] failure\n") {
		t.Fatalf("invalid incident messages: %q", parts)
	}
	for i, label := range []string{"📋 Logs before error", "🔴 Error"} {
		part := parts[i]
		if !strings.HasPrefix(part, label+"\n") || !strings.HasSuffix(part, "\n…\n"+label) ||
			!utf8.ValidString(part) || utf8.RuneCountInString(escapeHTML.Replace(part))+11 > q.maxChars {
			t.Fatalf("invalid truncated incident message: %q", part)
		}
	}
}

func TestCollectorWindowsAndShutdown(t *testing.T) {
	q := testQueue(t, 3500)
	c := collector{config: config{beforeLines: 2, batch: 5 * time.Minute, incident: 2 * time.Second}, queue: q, work: t.TempDir()}
	start := time.Now()
	handle := func(after time.Duration, line string) {
		t.Helper()
		if err := c.handle(record{"other", "worker", line}, start.Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	flush := func(after time.Duration) {
		t.Helper()
		if err := c.flushDue(start.Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	handle(0, "before")
	handle(0, "[ERROR] first")
	handle(0, "[ALERT] first")
	flush(2 * time.Second)
	handle(9*time.Second, "fresh context")
	handle(10*time.Second, "[ERROR] second")
	handle(15*time.Second, "[ALERT] second")
	handle(20*time.Second, "[ALERT] third")
	handle(30*time.Second, "more context")
	flush(time.Minute - time.Millisecond)
	if got := queued(t, q, "error"); len(got) != 2 {
		t.Fatalf("errors before deadline: %q", got)
	}
	if got := queued(t, q, "alert"); len(got) != 1 {
		t.Fatalf("alerts before deadline: %q", got)
	}
	flush(time.Minute)
	if got := queued(t, q, "alert"); len(got) != 2 || !strings.Contains(got[1], "[ALERT] second\n\n🔔 ALERT\n[worker] [ALERT] third") {
		t.Fatalf("accumulated alerts: %q", got)
	}
	flush(62 * time.Second)
	want := []string{
		"📋 Logs before error\n[worker] before\n📋 Logs before error",
		"🔴 Error\n[worker] [ERROR] first\n[worker] [ALERT] first\n🔴 Error",
		"📋 Logs before error\n[worker] fresh context\n📋 Logs before error",
		"🔴 Error\n[worker] [ERROR] second\n[worker] [ALERT] second\n[worker] [ALERT] third\n[worker] more context\n🔴 Error",
	}
	if got := queued(t, q, "error"); !reflect.DeepEqual(got, want) {
		t.Fatalf("error queue = %q, want %q", got, want)
	}
	handle(63*time.Second, "[ERROR] at shutdown")
	handle(64*time.Second, "[ALERT] at shutdown")
	if len(queued(t, q, "debug")) != 0 {
		t.Fatal("debug logs flushed before five minutes")
	}
	if err := c.flushAll(); err != nil {
		t.Fatal(err)
	}
	for channel, count := range map[string]int{"alert": 3, "error": 5, "debug": 1} {
		if got := queued(t, q, channel); len(got) != count || !strings.Contains(got[count-1], "at shutdown") {
			t.Fatalf("shutdown %s: %q", channel, got)
		}
	}
	if got, want := queued(t, q, "error")[4], "🔴 Error\n[worker] [ERROR] at shutdown\n[worker] [ALERT] at shutdown\n🔴 Error"; got != want {
		t.Fatalf("error without preceding context = %q, want %q", got, want)
	}
}

func TestShutdownDrainsOnceAndRespectsChatRateLimit(t *testing.T) {
	q := testQueue(t, 3500)
	for _, channel := range []string{"debug", "error", "alert"} {
		if err := q.add(channel, channel); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	s := chatSender{queue: q, channels: []string{"alert", "error", "debug"}, post: func(_ context.Context, _, body string) error {
		got = append(got, body)
		if body == "alert" {
			return errors.New("temporary failure")
		}
		if body == "error" {
			return &maxRateLimit{delay: time.Minute}
		}
		return nil
	}}
	s.drain(context.Background())
	if want := []string{"alert", "error"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("shutdown attempts = %q, want %q", got, want)
	}
}

func TestQueueRetriesFirstFileAndKeepsOrder(t *testing.T) {
	q := testQueue(t, 3500)
	for _, body := range []string{"first", "second"} {
		if err := q.add("alert", body); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(q.dir, "alert", ".message.hidden"), []byte("hidden"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var got []string
	post := func(_ context.Context, chat, body string) error {
		got = append(got, chat+": "+body)
		switch len(got) {
		case 1:
			return errors.New("temporary failure")
		case 3:
			cancel()
		}
		return nil
	}
	s := chatSender{queue: q, chat: "42", channels: []string{"alert"}, post: post, retry: time.Millisecond, lastBatch: make(map[string]sentBatch)}
	s.sendNext(ctx, time.Now())
	s.sendNext(ctx, s.backoff)
	s.sendNext(ctx, s.lastBatch["alert"].next.Add(-time.Millisecond))
	s.sendNext(ctx, s.lastBatch["alert"].next)
	if want := []string{"42: first", "42: first", "42: second"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("attempts = %q, want %q", got, want)
	}
	if got := queued(t, q, "alert"); !reflect.DeepEqual(got, []string{"hidden"}) {
		t.Fatalf("remaining files = %q", got)
	}
}

func TestChatSenderPacesChunksAndShares429AcrossChannels(t *testing.T) {
	q := testQueue(t, 100)
	if err := q.add("alert", strings.Repeat("a", 100)); err != nil {
		t.Fatal(err)
	}
	if err := q.add("error", "error"); err != nil {
		t.Fatal(err)
	}
	var got []string
	s := chatSender{
		queue: q, channels: []string{"alert", "error"}, spacing: time.Second,
		retry: 30 * time.Second, lastBatch: make(map[string]sentBatch),
		post: func(_ context.Context, _, body string) error {
			got = append(got, body)
			if len(got) == 1 {
				return &maxRateLimit{delay: 2 * time.Minute}
			}
			return nil
		},
	}
	ctx := context.Background()
	s.sendNext(ctx, time.Now())
	s.sendNext(ctx, s.limited.Add(-time.Millisecond))
	if len(got) != 1 {
		t.Fatalf("attempts during cooldown: %q", got)
	}
	// Expire the cooldown while keeping request start times on the real clock.
	s.limited = s.next
	s.sendNext(ctx, s.limited)
	s.sendNext(ctx, s.next.Add(-time.Millisecond))
	if len(got) != 2 {
		t.Fatalf("attempts before the next one-second slot: %q", got)
	}
	s.sendNext(ctx, s.next)
	if len(got) != 3 || len(got[1]) != 89 || len(got[2]) != 11 {
		t.Fatalf("first batch attempts: %q", got)
	}
	s.sendNext(ctx, s.next)
	if len(got) != 4 || got[3] != "error" {
		t.Fatalf("attempts = %q", got)
	}
}
