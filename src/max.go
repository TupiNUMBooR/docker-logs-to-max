package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type sender func(context.Context, string, string) error

type maxRateLimit struct {
	delay time.Duration
	body  string
}

func (e *maxRateLimit) Error() string { return "MAX HTTP 429: " + e.body }

var chatID = regexp.MustCompile(`^-?[0-9]+$`)
var escapeHTML = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func newSender(c config) sender {
	if c.postCommand != "" {
		return func(ctx context.Context, chat, body string) error {
			cmd := exec.CommandContext(ctx, c.postCommand, chat)
			cmd.Stdin = strings.NewReader(body)
			cmd.Stderr = os.Stderr
			return cmd.Run()
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	client := &http.Client{
		Transport: transport, Timeout: 60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return func(ctx context.Context, chat, body string) error {
		err := postMAX(ctx, client, c, chat, body)
		if err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, logLine("post-message.sh", "[ERROR] "+err.Error()))
		}
		return err
	}
}

func postMAX(ctx context.Context, client *http.Client, c config, chat, body string) error {
	if !chatID.MatchString(chat) {
		return fmt.Errorf("invalid chat_id")
	}
	// The Bash sender stripped one newline from stdin. Queue files have no
	// added newline, so a newline at the end of a chunk receives that treatment.
	text := "<pre>" + escapeHTML.Replace(strings.TrimSuffix(body, "\n")) + "</pre>"
	if n := utf8.RuneCountInString(text); n <= 11 || n > 4000 {
		return fmt.Errorf("invalid message text")
	}
	payload, err := json.Marshal(struct {
		Text   string `json:"text"`
		Format string `json:"format"`
	}{text, "html"})
	if err != nil {
		return err
	}
	query := url.Values{"chat_id": {chat}}
	endpoint := strings.TrimSuffix(c.apiURL, "/") + "/messages?" + query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("invalid MAX API URL")
	}
	request.Header.Set("Authorization", c.token)
	request.Header.Set("Content-Type", "application/json")
	if c.verbose {
		fmt.Fprintln(os.Stderr, logLine("post-message.sh", "POST /messages?chat_id="+chat))
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("MAX request failed: %w", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return fmt.Errorf("reading MAX response: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		var compact bytes.Buffer
		if json.Compact(&compact, data) == nil {
			data = compact.Bytes()
		}
		if response.StatusCode == http.StatusTooManyRequests {
			return &maxRateLimit{delay: retryAfter(response.Header.Get("Retry-After"), time.Now()), body: string(data)}
		}
		return fmt.Errorf("MAX HTTP %d: %s", response.StatusCode, data)
	}
	var result struct {
		Message struct {
			Body struct{ MID string }
		}
	}
	if json.Unmarshal(data, &result) != nil || result.Message.Body.MID == "" {
		return fmt.Errorf("MAX returned no message.body.mid")
	}
	return nil
}

func retryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseUint(value, 10, 33); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, date.Sub(now))
	}
	return 0
}
