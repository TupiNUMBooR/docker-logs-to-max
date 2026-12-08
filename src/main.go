package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

var version = "dev"

type config struct {
	version, token, debugChat, alertChat, apiURL, postCommand string
	verbose                                                   bool
	batch, incident, retry, scan                              time.Duration
	maxChars, beforeLines                                     int
}

func configuration() (config, error) {
	c := config{
		version: env("VERSION", version), token: os.Getenv("MAX_BOT_TOKEN"),
		debugChat: os.Getenv("MAX_DEBUG_CHAT_ID"), alertChat: os.Getenv("MAX_ALERT_CHAT_ID"),
		apiURL:      env("MAX_API_URL", "https://platform-api2.max.ru"),
		postCommand: os.Getenv("POST_MESSAGE"), verbose: os.Getenv("VERBOSE") == "1",
	}
	for _, name := range []string{"MAX_BOT_TOKEN", "MAX_DEBUG_CHAT_ID", "MAX_ALERT_CHAT_ID"} {
		if os.Getenv(name) == "" {
			return c, fmt.Errorf("%s is required", name)
		}
	}
	for _, setting := range []struct {
		name, fallback string
		target         *time.Duration
	}{
		{"LOG_BATCH_SECONDS", "300", &c.batch}, {"INCIDENT_DELAY_SECONDS", "2", &c.incident},
		{"SEND_RETRY_SECONDS", "30", &c.retry}, {"CONTAINER_SCAN_SECONDS", "1", &c.scan},
	} {
		seconds, err := strconv.ParseUint(env(setting.name, setting.fallback), 10, 33)
		if err != nil || seconds == 0 {
			return c, fmt.Errorf("invalid %s", setting.name)
		}
		*setting.target = time.Duration(seconds) * time.Second
	}
	for _, setting := range []struct {
		name, fallback string
		minimum        uint64
		target         *int
	}{
		{"LOG_MAX_CHARS", "3500", 100, &c.maxChars}, {"CONTEXT_BEFORE_LINES", "10", 1, &c.beforeLines},
	} {
		n, err := strconv.ParseUint(env(setting.name, setting.fallback), 10, strconv.IntSize-1)
		if err != nil || n < setting.minimum {
			return c, fmt.Errorf("invalid %s", setting.name)
		}
		*setting.target = int(n)
	}
	if c.postCommand != "" {
		info, err := os.Stat(c.postCommand)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return c, errors.New("POST_MESSAGE is not executable")
		}
	}
	return c, nil
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func logLine(component, message string) string {
	return fmt.Sprintf("[%s] [%s] %s", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), component, message)
}

func logf(format string, args ...any) {
	fmt.Fprintln(os.Stderr, logLine("entrypoint.sh", fmt.Sprintf(format, args...)))
}

func run(ctx context.Context, c config) error {
	work, err := os.MkdirTemp("", "docker-logs-to-max.")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	q := &queue{dir: filepath.Join(work, "queue"), maxChars: c.maxChars}
	for _, name := range []string{"debug", "error", "alert"} {
		if err := os.MkdirAll(filepath.Join(q.dir, name), 0700); err != nil {
			return err
		}
	}

	docker, err := openDocker(ctx)
	if err != nil {
		return err
	}
	defer docker.close()
	started := time.Now().UTC().Truncate(time.Second)
	post := newSender(c)
	aggregator := collector{config: c, queue: q, work: work, self: docker.self}
	if err := aggregator.appendAlert(lifecycle("🟢 START", fmt.Sprintf("Starting docker-logs-to-max (version=%s)", c.version)), time.Now()); err != nil {
		return err
	}

	var workers sync.WaitGroup
	workerCtx, stopWorkers := context.WithCancel(context.Background())
	defer stopWorkers()
	shutdown := make(chan struct{})
	alertSender := &chatSender{queue: q, chat: c.alertChat, channels: []string{"alert", "error"}, post: post, retry: c.retry, spacing: time.Second}
	if c.debugChat == c.alertChat {
		alertSender.channels = append(alertSender.channels, "debug")
	} else {
		debugSender := &chatSender{queue: q, chat: c.debugChat, channels: []string{"debug"}, post: post, retry: c.retry, spacing: time.Second}
		workers.Go(func() { debugSender.run(workerCtx, shutdown) })
	}
	workers.Go(func() { alertSender.run(workerCtx, shutdown) })

	records := make(chan record)
	watchCtx, stopWatch := context.WithCancel(ctx)
	workers.Go(func() {
		docker.watch(watchCtx, started, c.scan, records)
	})
	err = aggregator.run(ctx, records)
	stopWatch()
	if ctx.Err() != nil {
		stop := lifecycle("🛑 STOP", fmt.Sprintf("Shutting down docker-logs-to-max (version=%s)", c.version))
		err = errors.Join(err, q.add("alert", stop))
		deadline := time.AfterFunc(8*time.Second, stopWorkers)
		defer deadline.Stop()
		close(shutdown)
	} else {
		stopWorkers()
	}
	workers.Wait()
	return err
}

func lifecycle(header, message string) string {
	line := logLine("INFO", message)
	fmt.Fprintln(os.Stderr, line)
	return header + "\n[docker-logs-to-max] " + line
}

func main() {
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "Unexpected arguments")
		os.Exit(2)
	}
	c, err := configuration()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(78)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, c); err != nil {
		logf("%v", err)
		os.Exit(1)
	}
}
