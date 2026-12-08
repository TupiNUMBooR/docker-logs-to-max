package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

const projectLabel = "com.docker.compose.project"
const logOverlap = time.Second

type dockerClient interface {
	ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error)
	ContainerLogs(context.Context, string, client.ContainerLogsOptions) (client.ContainerLogsResult, error)
}

type dockerSource struct {
	api           dockerClient
	self, project string
	close         func() error
}

func openDocker(ctx context.Context) (dockerSource, error) {
	api, err := client.New(client.FromEnv)
	if err != nil {
		return dockerSource{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result, err := api.ContainerInspect(ctx, env("HOSTNAME", ""), client.ContainerInspectOptions{})
	if err != nil {
		api.Close()
		return dockerSource{}, fmt.Errorf("cannot inspect own container: %w", err)
	}
	self := result.Container
	if self.ID == "" || self.Config == nil || self.Config.Labels[projectLabel] == "" {
		api.Close()
		return dockerSource{}, fmt.Errorf("compose project label missing")
	}
	return dockerSource{api, self.ID, self.Config.Labels[projectLabel], api.Close}, nil
}

type watchState struct {
	cursor     logCursor
	done       chan struct{}
	drainedRun string
}

func (s dockerSource) watch(ctx context.Context, started time.Time, interval time.Duration, out chan<- record) {
	var readers sync.WaitGroup
	defer readers.Wait()
	states := make(map[string]*watchState)
	for ctx.Err() == nil {
		s.scan(ctx, started, out, states, &readers)
		wait(ctx, interval)
	}
}

func (s dockerSource) scan(ctx context.Context, started time.Time, out chan<- record, states map[string]*watchState, readers *sync.WaitGroup) {
	scan, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	filters := make(client.Filters).Add("label", projectLabel+"="+s.project)
	list, err := s.api.ContainerList(scan, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		if ctx.Err() == nil {
			logf("Cannot list Compose containers: %v", err)
		}
		return
	}
	present := make(map[string]bool, len(list.Items))
	for _, item := range list.Items {
		id := item.ID
		present[id] = true
		state := states[id]
		if state != nil && state.active() {
			continue
		}
		if item.State == "created" || item.State == "removing" {
			continue
		}
		result, err := s.api.ContainerInspect(scan, id, client.ContainerInspectOptions{})
		info := result.Container
		if err != nil || info.Config == nil || info.State == nil {
			continue
		}
		run := info.State.StartedAt
		follow := info.State.Running && !info.State.Restarting
		if !follow {
			finished, err := time.Parse(time.RFC3339Nano, info.State.FinishedAt)
			if err != nil || finished.Before(started) || (state != nil && state.drainedRun == run) {
				continue
			}
		}
		if state == nil {
			state = &watchState{cursor: logCursor{start: started}}
			states[id] = state
		}
		name := strings.TrimPrefix(info.Name, "/")
		if name == "" {
			name = id
		}
		state.done = make(chan struct{})
		readers.Go(func() {
			defer close(state.done)
			err := s.read(ctx, record{id: id, name: name}, follow, info.Config.Tty, &state.cursor, out)
			if err != nil {
				if ctx.Err() == nil {
					logf("Cannot read Docker logs for %s: %v", name, err)
				}
				return
			}
			if !follow {
				state.drainedRun = run
			}
		})
	}
	for id, state := range states {
		if !present[id] && !state.active() {
			delete(states, id)
		}
	}
}

func (s *watchState) active() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

type logCursor struct {
	start, latest time.Time
	recent        map[logKey]int
}

// Identical entries with the same timestamp can occur more than once. Keep
// their counts so replay skips only the occurrences that were delivered.
type logKey struct {
	nanos int64
	body  [sha256.Size]byte
}

func (c *logCursor) since() time.Time {
	overlap := c.latest.Add(-logOverlap)
	if overlap.After(c.start) {
		return overlap
	}
	return c.start
}

func (c *logCursor) remember(at time.Time, key logKey) {
	if c.recent == nil {
		c.recent = make(map[logKey]int)
	}
	// Trim at second boundaries to avoid scanning the replay window for every log line.
	if at.After(c.latest) {
		previous := c.latest
		c.latest = at
		if previous.Unix() != at.Unix() {
			for old := range c.recent {
				if old.nanos < c.since().UnixNano() {
					delete(c.recent, old)
				}
			}
		}
	}
	if !at.Before(c.since()) {
		c.recent[key]++
	}
}

func (s dockerSource) read(ctx context.Context, line record, follow, tty bool, cursor *logCursor, out chan<- record) error {
	since := cursor.since()
	stream, err := s.api.ContainerLogs(ctx, line.id, client.ContainerLogsOptions{
		ShowStdout: true, ShowStderr: true, Follow: follow, Timestamps: true, Since: since.Format(time.RFC3339Nano),
	})
	if err != nil {
		return err
	}
	defer stream.Close()
	remaining := make(map[logKey]int, len(cursor.recent))
	for key, count := range cursor.recent {
		if key.nanos >= since.UnixNano() {
			remaining[key] = count
		}
	}
	accept := func(raw string) error {
		stamp, text, _ := strings.Cut(raw, " ")
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			return fmt.Errorf("Docker log line has no valid timestamp: %w", err)
		}
		// Docker can add the same timestamp to every fragment of a long line.
		text = strings.ReplaceAll(text, stamp+" ", "")
		key := logKey{at.UnixNano(), sha256.Sum256([]byte(text))}
		if remaining[key] > 0 {
			remaining[key]--
			return nil
		}
		line.text = text
		select {
		case <-ctx.Done():
			return ctx.Err()
		case out <- line:
			cursor.remember(at, key)
			return nil
		}
	}
	stdout, stderr := lineWriter{line: accept}, lineWriter{line: accept}
	if tty {
		_, err = io.Copy(&stdout, stream)
	} else {
		_, err = stdcopy.StdCopy(&stdout, &stderr, stream)
	}
	for _, writer := range []*lineWriter{&stdout, &stderr} {
		if err == nil && writer.buffer.Len() != 0 {
			err = accept(writer.buffer.String())
		}
	}
	return err
}

type lineWriter struct {
	buffer bytes.Buffer
	line   func(string) error
}

func (w *lineWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			w.buffer.Write(p)
			return written + len(p), nil
		}
		w.buffer.Write(p[:end])
		if err := w.line(w.buffer.String()); err != nil {
			return written, err
		}
		w.buffer.Reset()
		written += end + 1
		p = p[end+1:]
	}
	return written, nil
}
