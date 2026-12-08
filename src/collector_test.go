package main

import (
	"context"
	"errors"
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
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var bodies []string
	for _, file := range files {
		data, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, string(data))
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
	if got, want := queued(t, q, "error"), []string{"🚨 ERROR\n[worker] first\n[worker] second\n[worker] [WARN] slow\n[another] [ERROR] failed\n[worker] after"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("error queue = %q, want %q", got, want)
	}
	if got, want := queued(t, q, "alert"), []string{"🔔 ALERT\n[worker] [ALERT] now", "✅ SUCCESS\n[worker] [SUCCESS] done"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("alert queue = %q, want %q", got, want)
	}
	if got := queued(t, q, "debug"); len(got) != 0 {
		t.Fatalf("DEBUG flushed before its deadline: %q", got)
	}
	if err := c.flushDue(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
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
	q.send(ctx, "alert", "42", time.Millisecond, func(_ context.Context, chat, body string) error {
		got = append(got, chat+": "+body)
		switch len(got) {
		case 1:
			return errors.New("temporary failure")
		case 3:
			cancel()
		}
		return nil
	})
	if want := []string{"42: first", "42: first", "42: second"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("attempts = %q, want %q", got, want)
	}
	if got := queued(t, q, "alert"); !reflect.DeepEqual(got, []string{"hidden"}) {
		t.Fatalf("remaining files = %q", got)
	}
}
