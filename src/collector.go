package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	alertTag = regexp.MustCompile(`\[(SUCCESS|ALERT)\]`)
	errorTag = regexp.MustCompile(`(?i)(^|[^\pL\pN_])(error|err|fatal|critical|panic|exception|traceback|failed|failure)([^\pL\pN_]|$)`)
	warnTag  = regexp.MustCompile(`(?i)(^|[^\pL\pN_])(warn|warning|deprecated)([^\pL\pN_]|$)`)
)

type record struct{ id, name, text string }

type collector struct {
	config
	queue *queue
	work  string
	self  string

	debug         strings.Builder
	debugSize     int
	debugDeadline time.Time
	incidentFile  *os.File
	incidentUntil time.Time
	incidentError bool
	ring          []string
}

func (c *collector) run(ctx context.Context, records <-chan record) error {
	defer c.closeIncident()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case line := <-records:
			now := time.Now()
			if err := c.flushDue(now); err != nil {
				return err
			}
			if err := c.handle(line, now); err != nil {
				return err
			}
		case <-ticker.C:
			if err := c.flushDue(time.Now()); err != nil {
				return err
			}
		}
	}
}

func (c *collector) flushDue(now time.Time) error {
	if c.incidentFile != nil && !now.Before(c.incidentUntil) {
		if err := c.flushIncident(); err != nil {
			return err
		}
	}
	if !c.debugDeadline.IsZero() && !now.Before(c.debugDeadline) {
		return c.flushDebug()
	}
	return nil
}

func (c *collector) flushDebug() error {
	err := c.queue.add("debug", c.debug.String())
	c.debug.Reset()
	c.debugSize = 0
	c.debugDeadline = time.Time{}
	return err
}

func (c *collector) appendDebug(line string, now time.Time) error {
	runes := []rune(line)
	if c.debugSize+len(runes)+1 > c.maxChars {
		if err := c.flushDebug(); err != nil {
			return err
		}
	}
	for len(runes) > c.maxChars {
		if err := c.queue.add("debug", string(runes[:c.maxChars])); err != nil {
			return err
		}
		runes = runes[c.maxChars:]
	}
	if c.debugDeadline.IsZero() {
		c.debugDeadline = now.Add(c.batch)
	}
	if c.debugSize > 0 {
		c.debug.WriteByte('\n')
		c.debugSize++
	}
	c.debug.WriteString(string(runes))
	c.debugSize += len(runes)
	return nil
}

func (c *collector) handle(line record, now time.Time) error {
	formatted := "[" + line.name + "] " + line.text
	if err := c.appendDebug(formatted, now); err != nil {
		return err
	}
	if line.id != c.self {
		if match := alertTag.FindString(line.text); match != "" {
			header := "🔔 ALERT"
			if match == "[SUCCESS]" {
				header = "✅ SUCCESS"
			}
			return c.queue.add("alert", header+"\n"+formatted)
		}
		isError := errorTag.MatchString(line.text)
		if c.incidentFile == nil && (isError || warnTag.MatchString(line.text)) {
			if err := c.openIncident(now); err != nil {
				return err
			}
		}
		c.incidentError = c.incidentError || isError
	}
	if c.incidentFile != nil {
		if _, err := c.incidentFile.WriteString(formatted + "\n"); err != nil {
			return err
		}
	}
	if len(c.ring) == c.beforeLines {
		copy(c.ring, c.ring[1:])
		c.ring = c.ring[:len(c.ring)-1]
	}
	c.ring = append(c.ring, formatted)
	return nil
}

func (c *collector) openIncident(now time.Time) error {
	f, err := os.CreateTemp(c.work, ".incident.")
	if err != nil {
		return err
	}
	c.incidentFile, c.incidentUntil = f, now.Add(c.incident)
	for _, line := range c.ring {
		if _, err := f.WriteString(line + "\n"); err != nil {
			return err
		}
	}
	return nil
}

func (c *collector) closeIncident() {
	if c.incidentFile != nil {
		c.incidentFile.Close()
		os.Remove(c.incidentFile.Name())
		c.incidentFile = nil
	}
	c.incidentError = false
}

func (c *collector) flushIncident() error {
	defer c.closeIncident()
	if _, err := c.incidentFile.Seek(0, io.SeekStart); err != nil {
		return err
	}
	header := "⚠️ WARN"
	if c.incidentError {
		header = "🚨 ERROR"
	}
	reader := bufio.NewReader(c.incidentFile)
	chunk, size := header, utf8.RuneCountInString(header)
	headerSize, lineLimit := size, c.maxChars-size-1
	for {
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if len(line) != 0 {
			runes := []rune(strings.TrimSuffix(line, "\n"))
			for len(runes) > lineLimit {
				if chunk != header {
					if err := c.queue.add("error", chunk); err != nil {
						return err
					}
					chunk, size = header, headerSize
				}
				if err := c.queue.add("error", header+"\n"+string(runes[:lineLimit])); err != nil {
					return err
				}
				runes = runes[lineLimit:]
			}
			if size+1+len(runes) > c.maxChars {
				if err := c.queue.add("error", chunk); err != nil {
					return err
				}
				chunk, size = header, headerSize
			}
			chunk += "\n" + string(runes)
			size += 1 + len(runes)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if chunk != header {
		return c.queue.add("error", chunk)
	}
	return nil
}
