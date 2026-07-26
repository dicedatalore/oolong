package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openai/openai-go/v3/option"

	"github.com/dicedatalore/oolong/internal/chat"
)

func clientFor(srv *httptest.Server) *Client {
	return New("test", option.WithBaseURL(srv.URL), option.WithMaxRetries(0))
}

func sseEvent(w http.ResponseWriter, typ, data string) {
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, data)
}

func TestStreamChatDeltasAndUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for _, s := range []string{"Hello", ", ", "world"} {
			sseEvent(w, "response.output_text.delta",
				fmt.Sprintf(`{"type":"response.output_text.delta","delta":%q}`, s))
			fl.Flush()
		}
		sseEvent(w, "response.completed",
			`{"type":"response.completed","response":{"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}}`)
	}))
	defer srv.Close()

	ch := make(chan chat.StreamEvent)
	go clientFor(srv).StreamChat(context.Background(), "m", nil, chat.Options{}, ch)

	var got string
	var deltas int
	for ev := range ch {
		switch {
		case ev.Err != nil:
			t.Fatalf("unexpected error: %v", ev.Err)
		case ev.Done:
			if ev.Usage.InputTokens != 5 || ev.Usage.OutputTokens != 3 {
				t.Errorf("usage = %+v, want 5/3", ev.Usage)
			}
		default:
			deltas++
			got += ev.Delta
		}
	}
	if got != "Hello, world" || deltas != 3 {
		t.Errorf("got %q in %d deltas, want \"Hello, world\" in 3", got, deltas)
	}
}

func TestStreamChatAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"message":"bad key"}}`)
	}))
	defer srv.Close()

	ch := make(chan chat.StreamEvent)
	go clientFor(srv).StreamChat(context.Background(), "m", nil, chat.Options{}, ch)

	ev := <-ch
	if ev.Err == nil || ev.Err.Error() != "openai: bad key" {
		t.Errorf("err = %v, want openai: bad key", ev.Err)
	}
	if _, ok := <-ch; ok {
		t.Error("channel not closed after error")
	}
}

func TestStreamChatSendsMessageTypeForMultiTurnHistory(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		sseEvent(w, "response.completed",
			`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}))
	defer srv.Close()

	msgs := []chat.Message{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "reply"},
		{Role: "user", Content: "second"},
	}
	ch := make(chan chat.StreamEvent)
	go clientFor(srv).StreamChat(context.Background(), "m", msgs, chat.Options{}, ch)
	for ev := range ch {
		if ev.Err != nil {
			t.Fatalf("unexpected error: %v", ev.Err)
		}
	}

	var request struct {
		Input []struct {
			Role string `json:"role"`
			Type string `json:"type"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("unmarshal request body: %v\n%s", err, body)
	}
	if len(request.Input) != len(msgs) {
		t.Fatalf("input has %d items, want %d:\n%s", len(request.Input), len(msgs), body)
	}
	for i, item := range request.Input {
		if item.Role != msgs[i].Role || item.Type != "message" {
			t.Errorf("input[%d] = role %q, type %q; want role %q, type %q",
				i, item.Role, item.Type, msgs[i].Role, "message")
		}
	}
}

func TestStreamChatSendsImages(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		sseEvent(w, "response.completed",
			`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}))
	defer srv.Close()

	msgs := []chat.Message{{Role: "user", Content: "look", Images: [][]byte{{1, 2, 3}}}}
	ch := make(chan chat.StreamEvent)
	go clientFor(srv).StreamChat(context.Background(), "m", msgs, chat.Options{}, ch)
	for ev := range ch {
		if ev.Err != nil {
			t.Fatalf("unexpected error: %v", ev.Err)
		}
	}

	for _, want := range []string{
		`"text":"look"`,
		`"image_url":"data:image/png;base64,AQID"`, // base64 of 1,2,3
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("request body missing %s:\n%s", want, body)
		}
	}
}

func TestStreamChatSendsFilesAndSniffsImageMIME(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		sseEvent(w, "response.completed",
			`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}))
	defer srv.Close()

	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0, 0, 0}
	msgs := []chat.Message{{
		Role:    "user",
		Content: "review this",
		Files:   []chat.File{{Name: "main.go", Text: "package main\n"}},
		Images:  [][]byte{jpeg},
	}}
	ch := make(chan chat.StreamEvent)
	go clientFor(srv).StreamChat(context.Background(), "m", msgs, chat.Options{}, ch)
	for ev := range ch {
		if ev.Err != nil {
			t.Fatalf("unexpected error: %v", ev.Err)
		}
	}

	for _, want := range []string{
		`"text":"review this"`,
		`"text":"File: main.go\n` + "```" + `\npackage main\n` + "```" + `"`,
		`"image_url":"data:image/jpeg;base64,`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("request body missing %s:\n%s", want, body)
		}
	}
}

func TestFileBlockGrowsFencePastContent(t *testing.T) {
	got := fileBlock(chat.File{Name: "notes.md", Text: "```go\ncode\n```\n"})
	if !strings.Contains(got, "````\n```go\ncode\n```\n````") {
		t.Errorf("fence not grown past the content's own fence:\n%s", got)
	}
}

func TestStreamChatSendsOptions(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		sseEvent(w, "response.completed",
			`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}))
	defer srv.Close()

	drain := func(opts chat.Options) string {
		ch := make(chan chat.StreamEvent)
		go clientFor(srv).StreamChat(context.Background(), "m", nil, opts, ch)
		for ev := range ch {
			if ev.Err != nil {
				t.Fatalf("unexpected error: %v", ev.Err)
			}
		}
		return string(body)
	}

	got := drain(chat.Options{ReasoningEffort: "high", Verbosity: "low"})
	for _, want := range []string{
		`"reasoning":{"effort":"high"}`,
		`"text":{"verbosity":"low"}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("request body missing %s:\n%s", want, got)
		}
	}

	// Zero options must omit the parameters, leaving the server defaults.
	got = drain(chat.Options{})
	for _, banned := range []string{`"reasoning"`, `"verbosity"`} {
		if strings.Contains(got, banned) {
			t.Errorf("request body has %s despite zero options:\n%s", banned, got)
		}
	}
}

func TestStreamChatFailedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sseEvent(w, "response.failed",
			`{"type":"response.failed","response":{"error":{"code":"server_error","message":"boom"}}}`)
	}))
	defer srv.Close()

	ch := make(chan chat.StreamEvent)
	go clientFor(srv).StreamChat(context.Background(), "m", nil, chat.Options{}, ch)

	ev := <-ch
	if ev.Err == nil || ev.Err.Error() != "openai: boom" {
		t.Errorf("err = %v, want openai: boom", ev.Err)
	}
	if _, ok := <-ch; ok {
		t.Error("channel not closed after error")
	}
}

func TestStreamChatCancel(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		sseEvent(w, "response.output_text.delta",
			`{"type":"response.output_text.delta","delta":"partial"}`)
		fl.Flush()
		<-release
	}))
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan chat.StreamEvent)
	done := make(chan struct{})
	go func() {
		clientFor(srv).StreamChat(ctx, "m", nil, chat.Options{}, ch)
		close(done)
	}()

	if ev := <-ch; ev.Delta != "partial" {
		t.Fatalf("delta = %q, want partial", ev.Delta)
	}
	cancel() // nobody reads ch anymore; goroutine must still exit
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("StreamChat goroutine leaked after cancel")
	}
}

func TestValidateKey(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"valid", http.StatusOK, `{"data":[]}`, ""},
		{"unauthorized hides key", http.StatusUnauthorized, `{"error":{"message":"bad sk-secret"}}`, "invalid API key"},
		{"server error", http.StatusInternalServerError, `{"error":{"message":"down"}}`, "openai: HTTP 500"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.body)
			}))
			defer srv.Close()
			err := validateKey("sk-secret", option.WithBaseURL(srv.URL), option.WithMaxRetries(0))
			if tt.want == "" && err != nil {
				t.Fatalf("validateKey() error = %v", err)
			}
			if tt.want != "" && (err == nil || err.Error() != tt.want) {
				t.Fatalf("validateKey() error = %v, want %q", err, tt.want)
			}
			if err != nil && strings.Contains(err.Error(), "sk-secret") {
				t.Fatalf("validateKey() exposed credential: %v", err)
			}
		})
	}
}
