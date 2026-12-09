package create

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDeepSeekCreateChatCompletion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Fatalf("unexpected auth header: %q", got)
		}
		var req DeepSeekChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.Model != "deepseek-chat" || len(req.Messages) != 1 || req.Messages[0].Role != "user" {
			t.Fatalf("unexpected request: %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"cmpl-1",
			"model":"deepseek-chat",
			"choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}
		}`))
	}))
	defer srv.Close()

	client := NewDeepSeekAgentClient(context.Background())
	client.SetBaseURL(srv.URL)
	client.SetKeyResolver(func(uint64) string { return "test-key" })

	resp, err := client.CreateChatCompletion(context.Background(), 1, DeepSeekChatRequest{
		Model:    "deepseek-chat",
		Messages: []DeepSeekChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("CreateChatCompletion error: %v", err)
	}
	if len(resp.Choices) != 1 || resp.Choices[0].Message.Content != "hello" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.Usage.TotalTokens != 5 {
		t.Fatalf("usage total=%d, want 5", resp.Usage.TotalTokens)
	}
}

func TestDeepSeekCreateChatCompletionStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DeepSeekChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if !req.Stream {
			t.Fatalf("stream must be true")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	client := NewDeepSeekAgentClient(context.Background())
	client.SetBaseURL(srv.URL)
	client.SetKeyResolver(func(uint64) string { return "test-key" })

	var text string
	usage, err := client.CreateChatCompletionStream(context.Background(), 1, DeepSeekChatRequest{
		Model:    "deepseek-chat",
		Messages: []DeepSeekChatMessage{{Role: "user", Content: "hi"}},
	}, func(chunk DeepSeekStreamChunk) error {
		for _, choice := range chunk.Choices {
			text += choice.Delta.Content
		}
		return nil
	})
	if err != nil {
		t.Fatalf("CreateChatCompletionStream error: %v", err)
	}
	if text != "hello" {
		t.Fatalf("text=%q, want hello", text)
	}
	if usage == nil || usage.TotalTokens != 5 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
}

func TestDeepSeekTranscribeAudio(t *testing.T) {
	var gotAuth, gotFile string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tools/asr" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Fatalf("form file: %v", err)
		}
		defer func() { _ = file.Close() }()
		data, _ := io.ReadAll(file)
		gotFile = string(data)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"request_id":"r1","text":"Привет, как дела?","duration_ms":1500}`))
	}))
	defer srv.Close()

	client := NewDeepSeekAgentClient(context.Background())
	client.SetBaseURL(srv.URL)
	client.SetKeyResolver(func(uint64) string { return "test-key" })

	text, err := client.TranscribeAudio(context.Background(), 1, []byte("wav-data"), "speech.wav")
	if err != nil {
		t.Fatalf("TranscribeAudio error: %v", err)
	}
	if text != "Привет, как дела?" {
		t.Fatalf("text=%q, want transcription", text)
	}
	if gotAuth != "Bearer test-key" {
		t.Fatalf("Authorization=%q, want Bearer test-key", gotAuth)
	}
	if gotFile != "wav-data" {
		t.Fatalf("file body=%q, want wav-data", gotFile)
	}
}
