package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

type queue struct {
	dir      string
	maxChars int
	seq      uint64
}

func (q *queue) add(channel, body string) error {
	return q.addReader(channel, strings.NewReader(body))
}

func (q *queue) addIncident(before string, body io.Reader) error {
	previous, err := incidentMessage("📋 Logs before error", strings.NewReader(before), q.maxChars-11)
	if err != nil {
		return err
	}
	incident, err := incidentMessage("🔴 Error", body, q.maxChars-11)
	if err != nil {
		return err
	}
	return q.addReader("error", strings.NewReader(previous), strings.NewReader(incident))
}

func incidentMessage(label string, body io.Reader, limit int) (string, error) {
	text, err := messagePrefix(body, limit-2*(utf8.RuneCountInString(label)+1))
	if err != nil || text == "" {
		return "", err
	}
	return label + "\n" + text + "\n" + label, nil
}

func messagePrefix(body io.Reader, limit int) (string, error) {
	r := bufio.NewReader(body)
	var text strings.Builder
	size, cutAt := 0, 0
	for {
		char, _, err := r.ReadRune()
		if errors.Is(err, io.EOF) {
			return text.String(), nil
		}
		if err != nil {
			return "", err
		}
		width := escapedWidth(char)
		if size+width > limit {
			return text.String()[:cutAt] + "\n…", nil
		}
		text.WriteRune(char)
		size += width
		if size <= limit-2 {
			cutAt = text.Len()
		}
	}
}

func (q *queue) addReader(channel string, bodies ...io.Reader) error {
	dir := filepath.Join(q.dir, channel)
	staging, err := os.MkdirTemp(dir, ".batch.")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	var part strings.Builder
	size, index := 0, 0
	save := func() error {
		name := filepath.Join(staging, fmt.Sprintf("%09d.txt", index))
		if err := os.WriteFile(name, []byte(part.String()), 0600); err != nil {
			return err
		}
		part.Reset()
		size = 0
		index++
		return nil
	}
	for _, body := range bodies {
		r := bufio.NewReader(body)
		for {
			char, _, err := r.ReadRune()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			width := escapedWidth(char)
			if size+width > q.maxChars-11 {
				if err := save(); err != nil {
					return err
				}
			}
			part.WriteRune(char)
			size += width
		}
		if part.Len() > 0 {
			if err := save(); err != nil {
				return err
			}
		}
	}
	if index == 0 {
		return nil
	}
	q.seq++
	return os.Rename(staging, filepath.Join(dir, fmt.Sprintf("%020d", q.seq)))
}

func escapedWidth(char rune) int {
	switch char {
	case '&':
		return 5
	case '<', '>':
		return 4
	default:
		return 1
	}
}

func (q *queue) pending(channel string, firstOnly bool) []string {
	dir := filepath.Join(q.dir, channel)
	entries, err := os.ReadDir(dir)
	if err != nil {
		logf("Cannot read %s queue: %v", channel, err)
		return nil
	}
	var paths []string
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		batch := filepath.Join(dir, entry.Name())
		parts, err := os.ReadDir(batch)
		if err != nil {
			logf("Cannot read %s batch: %v", channel, err)
			continue
		}
		if len(parts) == 0 {
			_ = os.Remove(batch)
		}
		for _, part := range parts {
			if part.Type().IsRegular() && strings.HasSuffix(part.Name(), ".txt") {
				paths = append(paths, filepath.Join(batch, part.Name()))
				if firstOnly {
					return paths
				}
			}
		}
	}
	return paths
}

type sentBatch struct {
	id   string
	next time.Time
}

type chatSender struct {
	queue     *queue
	chat      string
	channels  []string
	post      sender
	retry     time.Duration
	spacing   time.Duration
	next      time.Time
	limited   time.Time
	backoff   time.Time
	delay     time.Duration
	lastBatch map[string]sentBatch
}

func (s *chatSender) run(ctx context.Context, shutdown <-chan struct{}) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	s.lastBatch = make(map[string]sentBatch)
	for ctx.Err() == nil {
		select {
		case <-shutdown:
			s.drain(ctx)
			return
		default:
		}
		s.sendNext(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-shutdown:
			s.drain(ctx)
			return
		case <-ticker.C:
		}
	}
}

func (s *chatSender) sendNext(ctx context.Context, now time.Time) {
	if now.Before(s.next) || now.Before(s.limited) || now.Before(s.backoff) {
		return
	}
	for _, channel := range s.channels {
		paths := s.queue.pending(channel, true)
		if len(paths) == 0 {
			continue
		}
		path := paths[0]
		batch := filepath.Dir(path)
		last := s.lastBatch[channel]
		if channel != "debug" && batch != last.id && now.Before(last.next) {
			continue
		}
		if err := s.sendFile(ctx, path); err != nil {
			if ctx.Err() == nil {
				var limited *maxRateLimit
				initial := s.retry
				if errors.As(err, &limited) && limited.delay == 0 {
					initial = max(initial, time.Minute)
				}
				s.delay = max(initial, 2*min(s.delay, 150*time.Second))
				if limited != nil {
					s.limited = time.Now().Add(max(s.delay, limited.delay))
					logf("Send to %s rate limited for %s", channel, time.Until(s.limited).Round(time.Second))
				} else {
					s.backoff = time.Now().Add(s.delay)
					logf("Send to %s failed; retry in %s", channel, s.delay)
				}
			}
		} else {
			s.delay = 0
			if batch != last.id {
				s.lastBatch[channel] = sentBatch{id: batch, next: s.next.Add(time.Minute - s.spacing)}
			}
		}
		return
	}
}

func (s *chatSender) drain(ctx context.Context) {
	for _, channel := range s.channels {
		for _, path := range s.queue.pending(channel, false) {
			if ctx.Err() != nil || time.Now().Before(s.limited) {
				return
			}
			wait(ctx, time.Until(s.next))
			if ctx.Err() != nil {
				return
			}
			if err := s.sendFile(ctx, path); err != nil {
				logf("Shutdown send to %s failed: %v", channel, err)
				var limited *maxRateLimit
				if errors.As(err, &limited) {
					return
				}
			}
		}
	}
}

func (s *chatSender) sendFile(ctx context.Context, path string) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	s.next = time.Now().Add(s.spacing)
	if err := s.post(ctx, s.chat, string(body)); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		logf("Cannot remove sent message: %v", err)
	}
	return nil
}

func wait(ctx context.Context, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}
