package create

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestDeepSeekTranscribeAudioRejectsOversize(t *testing.T) {
	client := NewDeepSeekAgentClient(context.Background())
	client.SetBaseURL("http://127.0.0.1:1")
	client.SetKeyResolver(func(uint64) string { return "test-key" })

	data := make([]byte, DeepSeekASRMaxBytes+1)
	if _, err := client.TranscribeAudio(context.Background(), 1, data, "a.wav"); err == nil {
		t.Fatal("oversized audio must be rejected")
	}
}

func TestDeepSeekBillingChars(t *testing.T) {
	if got := DeepSeekBillingChars("你好"); got != 4 {
		t.Fatalf("billing chars for 你好 = %d, want 4", got)
	}
	if got := DeepSeekBillingChars("hi 42"); got != 5 {
		t.Fatalf("billing chars for %q = %d, want 5", "hi 42", got)
	}
}

func TestDeepSeekSynthesizeSpeech(t *testing.T) {
	var gotAuth string
	var gotReq DeepSeekTTSRequest
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write([]byte{1, 2, 3, 4})
	}))
	defer srv.Close()

	client := NewDeepSeekAgentClient(context.Background())
	client.SetBaseURL(srv.URL)
	client.SetKeyResolver(func(uint64) string { return "test-key" })

	body, contentType, err := client.SynthesizeSpeech(context.Background(), 1, DeepSeekTTSRequest{
		Text:   "привет",
		Voice:  "tide",
		Format: "wav",
	})
	if err != nil {
		t.Fatalf("SynthesizeSpeech error: %v", err)
	}
	defer func() { _ = body.Close() }()
	data, _ := io.ReadAll(body)
	if len(data) != 4 {
		t.Fatalf("audio len=%d, want 4", len(data))
	}
	if gotPath != "/v1/tools/tts" {
		t.Fatalf("path=%q, want /v1/tools/tts", gotPath)
	}
	if gotAuth != "Bearer test-key" {
		t.Fatalf("Authorization=%q, want Bearer test-key", gotAuth)
	}
	if gotReq.Text != "привет" || gotReq.Voice != "tide" || gotReq.Format != "wav" {
		t.Fatalf("unexpected request: %+v", gotReq)
	}
	if contentType != "audio/wav" {
		t.Fatalf("contentType=%q, want audio/wav", contentType)
	}
}

func TestDeepSeekSynthesizeSpeechDefaultsAndValidation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DeepSeekTTSRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.Voice != DeepSeekTTSVoiceStella || req.Format != DeepSeekTTSFormatPCM {
			t.Fatalf("unexpected defaults: %+v", req)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte{1, 2})
	}))
	defer srv.Close()

	client := NewDeepSeekAgentClient(context.Background())
	client.SetBaseURL(srv.URL)
	client.SetKeyResolver(func(uint64) string { return "test-key" })

	body, contentType, err := client.SynthesizeSpeech(context.Background(), 1, DeepSeekTTSRequest{Text: "hello"})
	if err != nil {
		t.Fatalf("SynthesizeSpeech error: %v", err)
	}
	_ = body.Close()
	if contentType != "audio/pcm" {
		t.Fatalf("contentType=%q, want audio/pcm", contentType)
	}

	if _, _, err := client.SynthesizeSpeech(context.Background(), 1, DeepSeekTTSRequest{Text: "  "}); err == nil {
		t.Fatal("empty text must be rejected")
	}
	if _, _, err := client.SynthesizeSpeech(context.Background(), 1, DeepSeekTTSRequest{Text: "hi", Voice: "unknown"}); err == nil {
		t.Fatal("unknown voice must be rejected")
	}
	if _, _, err := client.SynthesizeSpeech(context.Background(), 1, DeepSeekTTSRequest{Text: "hi", Format: "opus"}); err == nil {
		t.Fatal("opus over HTTP must be rejected")
	}
	if _, _, err := client.SynthesizeSpeech(context.Background(), 1, DeepSeekTTSRequest{Text: strings.Repeat("a", DeepSeekTTSMaxBillingChars+1)}); err == nil {
		t.Fatal("too long text must be rejected")
	}
}

func TestDeepSeekSynthesizeSpeechStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DeepSeekTTSRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.Format != DeepSeekTTSFormatPCM {
			t.Fatalf("stream format=%q, want pcm", req.Format)
		}
		w.Header().Set("Content-Type", "audio/pcm")
		_, _ = w.Write([]byte{1, 2, 3, 4, 5})
	}))
	defer srv.Close()

	client := NewDeepSeekAgentClient(context.Background())
	client.SetBaseURL(srv.URL)
	client.SetKeyResolver(func(uint64) string { return "test-key" })

	chunks, err := client.SynthesizeSpeechStream(context.Background(), 1, DeepSeekTTSRequest{
		Text:   "hello",
		Format: "wav",
	})
	if err != nil {
		t.Fatalf("SynthesizeSpeechStream error: %v", err)
	}
	var all []byte
	for chunk := range chunks {
		if len(chunk)%2 != 0 {
			t.Fatalf("chunk len=%d must be even", len(chunk))
		}
		all = append(all, chunk...)
	}
	if len(all) != 4 {
		t.Fatalf("streamed len=%d, want 4 aligned bytes", len(all))
	}
}
