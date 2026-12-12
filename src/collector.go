package main

import (
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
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

	debug          *os.File
	debugDeadline  time.Time
	alerts         strings.Builder
	alertUntil     time.Time
	lastAlert      time.Time
	lastIncident   time.Time
	incidentFile   *os.File
	incidentUntil  time.Time
	incidentError  bool
	incidentStart  int64
	incidentBefore string
	ring           []string
}

func (c *collector) run(ctx context.Context, records <-chan record) error {
	defer c.closeIncident()
	defer c.closeDebug()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return c.flushAll()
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
	if c.alerts.Len() > 0 && !now.Before(c.alertUntil) {
		if err := c.flushAlerts(now); err != nil {
			return err
		}
	}
	if c.incidentFile != nil && !now.Before(c.incidentUntil) {
		if err := c.flushIncident(); err != nil {
			return err
		}
		c.lastIncident = now
	}
	if !c.debugDeadline.IsZero() && !now.Before(c.debugDeadline) {
		return c.flushDebug()
	}
	return nil
}

func (c *collector) flushAll() error {
	var alertErr, incidentErr, debugErr error
	if c.alerts.Len() > 0 {
		alertErr = c.flushAlerts(time.Now())
	}
	if c.incidentFile != nil {
		incidentErr = c.flushIncident()
	}
	if c.debug != nil {
		debugErr = c.flushDebug()
	}
	return errors.Join(alertErr, incidentErr, debugErr)
}

func (c *collector) flushAlerts(now time.Time) error {
	err := c.queue.add("alert", c.alerts.String())
	c.alerts.Reset()
	c.lastAlert = now
	return err
}

func (c *collector) appendAlert(body string, now time.Time) error {
	if c.alerts.Len() == 0 {
		c.alertUntil = c.lastAlert.Add(time.Minute)
	} else {
		c.alerts.WriteString("\n\n")
	}
	c.alerts.WriteString(body)
	if !now.Before(c.alertUntil) {
		return c.flushAlerts(now)
	}
	return nil
}

func (c *collector) flushDebug() error {
	defer c.closeDebug()
	if _, err := c.debug.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return c.queue.addReader("debug", c.debug)
}

func (c *collector) closeDebug() {
	if c.debug != nil {
		c.debug.Close()
		os.Remove(c.debug.Name())
		c.debug = nil
	}
	c.debugDeadline = time.Time{}
}

func (c *collector) appendDebug(line string, now time.Time) error {
	if c.debug == nil {
		file, err := os.CreateTemp(c.work, ".debug.")
		if err != nil {
			return err
		}
		c.debug = file
		c.debugDeadline = now.Add(c.batch)
	} else {
		line = "\n" + line
	}
	_, err := c.debug.WriteString(line)
	return err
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
			if err := c.appendAlert(header+"\n"+formatted, now); err != nil {
				return err
			}
		} else {
			isError := errorTag.MatchString(line.text)
			if c.incidentFile == nil && (isError || warnTag.MatchString(line.text)) {
				if err := c.openIncident(now); err != nil {
					return err
				}
			}
			if isError && !c.incidentError {
				offset, err := c.incidentFile.Seek(0, io.SeekCurrent)
				if err != nil {
					return err
				}
				c.incidentError = true
				c.incidentStart = offset + 1 // Skip the newline added before this line.
				c.incidentBefore = strings.Join(c.ring, "\n")
			}
		}
	}
	if c.incidentFile != nil {
		if _, err := c.incidentFile.WriteString("\n" + formatted); err != nil {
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
	if earliest := c.lastIncident.Add(time.Minute); earliest.After(c.incidentUntil) {
		c.incidentUntil = earliest
	}
	c.incidentBefore = strings.Join(c.ring, "\n")
	return nil
}

func (c *collector) closeIncident() {
	if c.incidentFile != nil {
		c.incidentFile.Close()
		os.Remove(c.incidentFile.Name())
		c.incidentFile = nil
	}
	c.incidentError = false
	c.incidentStart = 0
	c.incidentBefore = ""
}

func (c *collector) flushIncident() error {
	defer c.closeIncident()
	if _, err := c.incidentFile.Seek(c.incidentStart, io.SeekStart); err != nil {
		return err
	}
	if c.incidentError {
		if err := c.queue.addIncident(c.incidentBefore, c.incidentFile); err != nil {
			return err
		}
	} else {
		header := "⚠️ WARN"
		if c.incidentBefore != "" {
			header += "\n" + c.incidentBefore
		}
		if err := c.queue.addReader("error", io.MultiReader(strings.NewReader(header), c.incidentFile)); err != nil {
			return err
		}
	}
	c.ring = c.ring[:0]
	return nil
}
