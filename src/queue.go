package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type queue struct {
	dir      string
	maxChars int
	seq      uint64
}

func (q *queue) add(channel, body string) error {
	dir := filepath.Join(q.dir, channel)
	for _, part := range splitEscaped(body, q.maxChars-11) {
		q.seq++
		name := fmt.Sprintf("%020d-%06d-%06d.txt", time.Now().Unix(), os.Getpid(), q.seq)
		if err := publish(dir, name, part); err != nil {
			return err
		}
	}
	return nil
}

func publish(dir, name, body string) error {
	f, err := os.CreateTemp(dir, ".message.")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(body)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}

func (q *queue) send(ctx context.Context, channel, chat string, retry time.Duration, post sender) {
	dir := filepath.Join(q.dir, channel)
	for ctx.Err() == nil {
		entries, err := os.ReadDir(dir)
		if err != nil {
			logf("Cannot read %s queue: %v", channel, err)
		}
		sent := false
		for _, entry := range entries {
			if !entry.Type().IsRegular() || strings.HasPrefix(entry.Name(), ".") || !strings.HasSuffix(entry.Name(), ".txt") {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			body, err := os.ReadFile(path)
			if err == nil {
				err = post(ctx, chat, string(body))
			}
			if err == nil {
				if err = os.Remove(path); err == nil {
					sent = true
				} else {
					logf("Cannot remove sent message from %s: %v", channel, err)
				}
			} else if ctx.Err() == nil {
				logf("Send to %s failed; retrying", channel)
			}
			break
		}
		if !sent {
			wait(ctx, retry)
		}
	}
}

func wait(ctx context.Context, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

func splitEscaped(body string, limit int) []string {
	var parts []string
	start, used := 0, 0
	for pos, char := range body {
		width := 1
		switch char {
		case '&':
			width = 5
		case '<', '>':
			width = 4
		}
		if used+width > limit {
			parts = append(parts, body[start:pos])
			start, used = pos, 0
		}
		used += width
	}
	if start < len(body) {
		parts = append(parts, body[start:])
	}
	return parts
}
