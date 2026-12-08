package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMAXRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" || r.URL.Query().Get("chat_id") != "-123" || r.Header.Get("Authorization") != "token" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		var data map[string]string
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data["format"] != "html" || data["text"] != `<pre>&lt;x&gt; &amp; "quoted"</pre>` {
			t.Errorf("unexpected payload %q: %v", data, err)
		}
		fmt.Fprint(w, `{"message":{"body":{"mid":"mid-456"}}}`)
	}))
	defer server.Close()
	if err := postMAX(context.Background(), server.Client(), config{apiURL: server.URL + "/v1/", token: "token"}, "-123", "<x> & \"quoted\"\n"); err != nil {
		t.Fatal(err)
	}
}

func TestMAXErrors(t *testing.T) {
	for _, tt := range []struct {
		name, chat, text, response, want string
		status                           int
	}{
		{"chat", "oops", "hello", "", "invalid chat_id", 0},
		{"empty", "123", "", "", "invalid message text", 0},
		{"expanded", "123", strings.Repeat("&", 900), "", "invalid message text", 0},
		{"unauthorized", "123", "hello", `{ "error": "no token" }`, `MAX HTTP 401: {"error":"no token"}`, 401},
		{"rate limit", "123", "hello", "slow down", "MAX HTTP 429", 429},
		{"invalid request", "123", "hello", "bad request", "MAX HTTP 400", 400},
		{"missing mid", "123", "hello", `{}`, "MAX returned no message.body.mid", 200},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.status == 0 {
					t.Error("unexpected network request")
					return
				}
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.response)
			}))
			defer server.Close()
			err := postMAX(context.Background(), server.Client(), config{apiURL: server.URL}, tt.chat, tt.text)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}
