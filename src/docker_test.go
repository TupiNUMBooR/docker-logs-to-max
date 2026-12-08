package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

type replayDocker struct {
	dockerClient
	streams []io.Reader
	options []client.ContainerLogsOptions
}

func (d *replayDocker) ContainerLogs(_ context.Context, _ string, opts client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	stream := d.streams[len(d.options)]
	d.options = append(d.options, opts)
	return io.NopCloser(stream), nil
}

func TestDockerReplay(t *testing.T) {
	start := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	first := start.Add(2 * time.Second)
	second := start.Add(5 * time.Second)
	third := start.Add(9 * time.Second)
	longLine := strings.Repeat("тест", 20000)
	firstLog := first.Format(time.RFC3339Nano) + " first\n"
	secondLog := second.Format(time.RFC3339Nano) + " repeated\n"
	thirdStamp := third.Format(time.RFC3339Nano) + " "
	thirdLog := thirdStamp + longLine[:16384] + thirdStamp + longLine[16384:] + "\n"
	for _, tty := range []bool{false, true} {
		name := "multiplexed"
		if tty {
			name = "tty"
		}
		t.Run(name, func(t *testing.T) {
			stream := func(lines ...string) io.Reader {
				if tty {
					return strings.NewReader(strings.Join(lines, ""))
				}
				var buf bytes.Buffer
				for i, line := range lines {
					var header [8]byte
					header[0] = byte(stdcopy.Stdout) + byte(i%2)
					binary.BigEndian.PutUint32(header[4:], uint32(len(line)))
					buf.Write(header[:])
					buf.WriteString(line)
				}
				return &buf
			}
			d := &replayDocker{streams: []io.Reader{
				stream(firstLog, secondLog, secondLog),
				stream(secondLog, secondLog, secondLog, thirdLog),
			}}
			source := dockerSource{api: d}
			cursor := logCursor{start: start}
			out := make(chan record, 8)
			for range 2 {
				if err := source.read(t.Context(), record{id: "id", name: "worker"}, true, tty, &cursor, out); err != nil {
					t.Fatal(err)
				}
			}
			var got []string
			close(out)
			for line := range out {
				got = append(got, line.text)
			}
			want := []string{"first", "repeated", "repeated", "repeated", longLine}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %d lines, want %d exact lines", len(got), len(want))
			}
			if d.options[0].Since != start.Format(time.RFC3339Nano) || d.options[1].Since != second.Add(-logOverlap).Format(time.RFC3339Nano) || !d.options[1].Timestamps {
				t.Fatalf("unexpected requests: %+v", d.options)
			}
		})
	}
}

func TestDockerReadsFromStartupIfInterruptedBeforeFirstLine(t *testing.T) {
	start := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	d := &replayDocker{streams: []io.Reader{strings.NewReader(""), strings.NewReader("")}}
	source := dockerSource{api: d}
	cursor := logCursor{start: start}
	for range 2 {
		if err := source.read(t.Context(), record{id: "id"}, true, true, &cursor, nil); err != nil {
			t.Fatal(err)
		}
	}
	if d.options[1].Since != start.Format(time.RFC3339Nano) {
		t.Fatalf("since = %s, want startup timestamp", d.options[1].Since)
	}
}

func TestDockerReplaysIncompleteLineAfterReadError(t *testing.T) {
	start := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	stamp := start.Add(2*time.Second).Format(time.RFC3339Nano) + " "
	first := stamp + "first\n"
	disconnected := errors.New("connection closed mid-line")
	d := &replayDocker{streams: []io.Reader{
		io.MultiReader(strings.NewReader(first+stamp+"sec"), iotest.ErrReader(disconnected)),
		strings.NewReader(first + stamp + "second\n"),
	}}
	source := dockerSource{api: d}
	cursor := logCursor{start: start}
	out := make(chan record, 4)
	line := record{id: "id", name: "worker"}
	if err := source.read(t.Context(), line, true, true, &cursor, out); !errors.Is(err, disconnected) {
		t.Fatalf("first read = %v, want %v", err, disconnected)
	}
	if err := source.read(t.Context(), line, true, true, &cursor, out); err != nil {
		t.Fatal(err)
	}
	close(out)
	var got []string
	for line := range out {
		got = append(got, line.text)
	}
	if want := []string{"first", "second"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}
