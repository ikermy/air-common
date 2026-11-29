package deepseek

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ikermy/air-common/v2/pkg/comdom"
	"github.com/ikermy/air-common/v2/pkg/model"
	"github.com/ikermy/air-common/v2/pkg/model/create"
)

type fakeActionHandler struct {
	called []string
}

func (f *fakeActionHandler) RunAction(_ context.Context, functionName, _ string, _ comdom.ProviderType, _ uint64) string {
	f.called = append(f.called, functionName)
	return `{"ok":true}`
}

func newTestModel(t *testing.T, url string, handler model.ActionHandler) (*Model, uint64, uint64) {
	t.Helper()
	client := create.NewDeepSeekAgentClient(context.Background())
	client.SetBaseURL(url)
	client.SetKeyResolver(func(uint64) string { return "test-key" })

	m := &Model{
		ctx:           context.Background(),
		client:        client,
		UserModelTTl:  time.Minute,
		actionHandler: handler,
	}
	ch := &model.Ch{DialogID: 10, TxCh: make(chan model.Message, 1), RxCh: make(chan model.Message, 1)}
	resp := &DeepSeekRespModel{
		Chan:    ch,
		ChanMap: map[uint64]*model.Ch{10: ch},
		Assist:  model.Assistant{UserID: 1, Provider: comdom.ProviderDeepSeek},
		AgentConfig: &AgentConfig{
			ModelName:    "deepseek-chat",
			SystemPrompt: "test",
		},
	}
	m.responders.Store(uint64(1), resp)
	m.dialogCache.Store(uint64(10), &DialogCache{
		dialogID: 10,
		Messages: []create.DeepSeekChatMessage{},
		ExpireAt: time.Now().Add(time.Minute),
	})
	return m, 1, 10
}

func TestRequestNonStreaming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"choices":[{"message":{"role":"assistant","content":"{\"message\":\"hi\",\"action\":{\"send_files\":[]},\"target\":false,\"operator\":false}"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}
		}`))
	}))
	defer srv.Close()

	m, userID, dialogID := newTestModel(t, srv.URL, nil)
	resp, err := m.Request(userID, dialogID, "hello")
	if err != nil {
		t.Fatalf("Request error: %v", err)
	}
	if resp.Message != "hi" {
		t.Fatalf("message=%q, want hi", resp.Message)
	}
}

func TestRequestNonStreamingToolCall(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		if requests == 1 {
			_, _ = w.Write([]byte(`{
				"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"do_it","arguments":"{}"}}
				]},"finish_reason":"tool_calls"}]
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"choices":[{"message":{"role":"assistant","content":"{\"message\":\"done\",\"action\":{\"send_files\":[]},\"target\":false,\"operator\":false}"},"finish_reason":"stop"}]
		}`))
	}))
	defer srv.Close()

	handler := &fakeActionHandler{}
	m, userID, dialogID := newTestModel(t, srv.URL, handler)
	resp, err := m.Request(userID, dialogID, "hello")
	if err != nil {
		t.Fatalf("Request error: %v", err)
	}
	if resp.Message != "done" {
		t.Fatalf("message=%q, want done", resp.Message)
	}
	if len(handler.called) != 1 || handler.called[0] != "do_it" {
		t.Fatalf("tool calls=%v", handler.called)
	}
}

func TestRequestStreaming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req create.DeepSeekChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if !req.Stream {
			t.Fatalf("stream must be true")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"message\\\":\\\"hi\\\"\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\",\\\"action\\\":{\\\"send_files\\\":[]},\\\"target\\\":false,\\\"operator\\\":false}\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	m, userID, dialogID := newTestModel(t, srv.URL, nil)
	var final string
	done := false
	err := m.RequestStreaming(userID, dialogID, "hello", func(delta string, isDone bool) error {
		if isDone {
			final = delta
			done = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RequestStreaming error: %v", err)
	}
	if !done {
		t.Fatal("done delta not received")
	}
	var assist model.AssistResponse
	if err := json.Unmarshal([]byte(final), &assist); err != nil {
		t.Fatalf("final delta is not JSON: %v (%q)", err, final)
	}
	if assist.Message != "hi" {
		t.Fatalf("message=%q, want hi", assist.Message)
	}
}

func TestParseAssistResponseFallback(t *testing.T) {
	resp := parseAssistResponse("plain text")
	if resp.Message != "plain text" {
		t.Fatalf("message=%q", resp.Message)
	}
}

func TestSortedToolCalls(t *testing.T) {
	calls := map[int]*create.DeepSeekToolCall{
		1: {Index: 1, ID: "b"},
		0: {Index: 0, ID: "a"},
	}
	sorted := sortedToolCalls(calls)
	if sorted[0].ID != "a" || sorted[1].ID != "b" {
		t.Fatalf("unexpected order: %+v", sorted)
	}
}
