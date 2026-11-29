package deepseek

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ikermy/air-common/v2/pkg/comdom"
	"github.com/ikermy/air-common/v2/pkg/model"
	"github.com/ikermy/air-common/v2/pkg/model/create"
)

// Request выполняет обычный (не стриминговый) запрос к DeepSeek.
func (m *Model) Request(userID uint64, dialogID uint64, text string, files ...model.FileUpload) (model.AssistResponse, error) {
	if strings.TrimSpace(text) == "" {
		if len(files) > 0 {
			return model.AssistResponse{}, fmt.Errorf("DeepSeek не поддерживает передачу файлов")
		}
		return model.AssistResponse{}, fmt.Errorf("пустое сообщение")
	}

	resp, messages, err := m.prepareMessages(userID, dialogID, text)
	if err != nil {
		return model.AssistResponse{}, err
	}

	for depth := 0; depth < int(create.MaxFunctionCalls); depth++ {
		req := m.buildRequest(resp, messages, false)
		chatResp, err := m.client.CreateChatCompletion(m.ctx, userID, req)
		if err != nil {
			return model.AssistResponse{}, fmt.Errorf("ошибка запроса к DeepSeek: %w", err)
		}
		if len(chatResp.Choices) == 0 {
			return model.AssistResponse{}, fmt.Errorf("DeepSeek вернул ответ без choices")
		}

		choice := chatResp.Choices[0]
		if len(choice.Message.ToolCalls) == 0 {
			answer := contentString(choice.Message.Content)
			m.addMessageToCache(dialogID, create.DeepSeekChatMessage{Role: "assistant", Content: answer})
			return parseAssistResponse(answer), nil
		}

		messages = append(messages, create.DeepSeekChatMessage{
			Role:      "assistant",
			ToolCalls: choice.Message.ToolCalls,
		})
		for _, call := range choice.Message.ToolCalls {
			result := m.runTool(resp, userID, call.Function.Name, call.Function.Arguments)
			messages = append(messages, create.DeepSeekChatMessage{
				Role:       "tool",
				ToolCallID: call.ID,
				Content:    result,
			})
		}
	}

	return model.AssistResponse{}, fmt.Errorf("превышен лимит вызовов инструментов DeepSeek")
}

// RequestStreaming выполняет стриминговый запрос к DeepSeek.
func (m *Model) RequestStreaming(userID uint64, dialogID uint64, text string, onDelta func(delta string, done bool) error, files ...model.FileUpload) error {
	if strings.TrimSpace(text) == "" {
		if len(files) > 0 {
			return fmt.Errorf("DeepSeek не поддерживает передачу файлов")
		}
		return fmt.Errorf("пустое сообщение")
	}

	resp, messages, err := m.prepareMessages(userID, dialogID, text)
	if err != nil {
		return err
	}

	for depth := 0; depth < int(create.MaxFunctionCalls); depth++ {
		req := m.buildRequest(resp, messages, true)

		var fullText strings.Builder
		toolCalls := make(map[int]*create.DeepSeekToolCall)

		usage, err := m.client.CreateChatCompletionStream(m.ctx, userID, req, func(chunk create.DeepSeekStreamChunk) error {
			for _, choice := range chunk.Choices {
				if choice.Delta.Content != "" {
					fullText.WriteString(choice.Delta.Content)
					if onDelta != nil {
						if err := onDelta(choice.Delta.Content, false); err != nil {
							return err
						}
					}
				}
				for _, tc := range choice.Delta.ToolCalls {
					acc, ok := toolCalls[tc.Index]
					if !ok {
						acc = &create.DeepSeekToolCall{Index: tc.Index, Type: "function"}
						toolCalls[tc.Index] = acc
					}
					if tc.ID != "" {
						acc.ID = tc.ID
					}
					if tc.Function.Name != "" {
						acc.Function.Name = tc.Function.Name
					}
					acc.Function.Arguments += tc.Function.Arguments
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("ошибка стриминга DeepSeek: %w", err)
		}

		if len(toolCalls) == 0 {
			answer := fullText.String()
			m.addMessageToCache(dialogID, create.DeepSeekChatMessage{Role: "assistant", Content: answer})

			if usage != nil && onDelta != nil {
				if payload, err := json.Marshal(tokenUsageEvent(usage)); err == nil {
					if err := onDelta(string(payload), false); err != nil {
						return err
					}
				}
			}

			assist := parseAssistResponse(answer)
			finalJSON, err := json.Marshal(assist)
			if err != nil {
				return fmt.Errorf("ошибка сериализации ответа DeepSeek: %w", err)
			}
			if onDelta != nil {
				return onDelta(string(finalJSON), true)
			}
			return nil
		}

		calls := sortedToolCalls(toolCalls)
		messages = append(messages, create.DeepSeekChatMessage{
			Role:      "assistant",
			ToolCalls: calls,
		})
		for _, call := range calls {
			result := m.runTool(resp, userID, call.Function.Name, call.Function.Arguments)
			if onDelta != nil {
				event := map[string]any{
					"type":      "function_result",
					"call_id":   call.ID,
					"name":      call.Function.Name,
					"content":   result,
					"timestamp": time.Now().Format(time.RFC3339),
				}
				if payload, err := json.Marshal(event); err == nil {
					if err := onDelta(string(payload), false); err != nil {
						return err
					}
				}
			}
			messages = append(messages, create.DeepSeekChatMessage{
				Role:       "tool",
				ToolCallID: call.ID,
				Content:    result,
			})
		}
	}

	return fmt.Errorf("превышен лимит вызовов инструментов DeepSeek")
}

// prepareMessages загружает конфигурацию, историю и добавляет сообщение пользователя.
func (m *Model) prepareMessages(userID uint64, dialogID uint64, text string) (*DeepSeekRespModel, []create.DeepSeekChatMessage, error) {
	respId, err := m.GetRespIdByDialogID(dialogID)
	if err != nil {
		return nil, nil, fmt.Errorf("респондент DeepSeek не найден для dialogID %d: %w", dialogID, err)
	}
	value, ok := m.responders.Load(respId)
	if !ok {
		return nil, nil, fmt.Errorf("респондент DeepSeek не найден для respId %d", respId)
	}
	resp := value.(*DeepSeekRespModel)
	if resp.AgentConfig == nil {
		return nil, nil, fmt.Errorf("конфигурация DeepSeek не загружена")
	}
	resp.TTL = time.Now().Add(m.UserModelTTl)

	messages, err := m.historyMessages(dialogID)
	if err != nil {
		return nil, nil, err
	}
	userMessage := create.DeepSeekChatMessage{Role: "user", Content: text}
	messages = append(messages, userMessage)
	m.addMessageToCache(dialogID, userMessage)

	if strings.TrimSpace(resp.AgentConfig.SystemPrompt) != "" {
		system := create.DeepSeekChatMessage{Role: "system", Content: resp.AgentConfig.SystemPrompt}
		messages = append([]create.DeepSeekChatMessage{system}, messages...)
	}
	return resp, messages, nil
}

// historyMessages возвращает историю из кэша или из БД.
func (m *Model) historyMessages(dialogID uint64) ([]create.DeepSeekChatMessage, error) {
	if cacheIface, ok := m.dialogCache.Load(dialogID); ok {
		cache := cacheIface.(*DialogCache)
		copied := make([]create.DeepSeekChatMessage, len(cache.Messages))
		copy(copied, cache.Messages)
		return copied, nil
	}
	return m.ConvertDialogToDeepSeekFormat(dialogID)
}

// ConvertDialogToDeepSeekFormat конвертирует историю диалога из БД.
func (m *Model) ConvertDialogToDeepSeekFormat(dialogID uint64) ([]create.DeepSeekChatMessage, error) {
	dialogData, err := m.db.ReadDialog(dialogID, create.DialogHistoryLimit)
	if err != nil {
		return nil, fmt.Errorf("ошибка чтения диалога: %w", err)
	}
	parsedMessages, err := model.ParseDialogHistory(dialogData)
	if err != nil {
		return nil, fmt.Errorf("ошибка парсинга истории: %w", err)
	}

	result := make([]create.DeepSeekChatMessage, 0, len(parsedMessages))
	for _, msg := range parsedMessages {
		role := "user"
		switch creator := msg.Creator.(type) {
		case float64:
			switch int(creator) {
			case 1, 4, 5:
				role = "assistant"
			}
		case string:
			if creator == "assistant" || creator == "model" {
				role = "assistant"
			}
		}

		messageText := ""
		if messageMap, ok := msg.Message.(map[string]any); ok {
			if text, ok := messageMap["message"].(string); ok {
				messageText = text
			}
		}
		if strings.TrimSpace(messageText) == "" {
			continue
		}
		result = append(result, create.DeepSeekChatMessage{Role: role, Content: messageText})
	}
	return result, nil
}

func (m *Model) buildRequest(resp *DeepSeekRespModel, messages []create.DeepSeekChatMessage, stream bool) create.DeepSeekChatRequest {
	req := create.DeepSeekChatRequest{
		Model:    resp.AgentConfig.ModelName,
		Messages: messages,
		Stream:   stream,
		ResponseFormat: map[string]any{
			"type": "json_object",
		},
	}
	if len(resp.AgentConfig.Tools) > 0 {
		req.Tools = resp.AgentConfig.Tools
		req.ToolChoice = "auto"
	}
	return req
}

func (m *Model) runTool(resp *DeepSeekRespModel, userID uint64, name, arguments string) string {
	if m.actionHandler == nil {
		return `{"error":"action handler not initialized"}`
	}
	return m.actionHandler.RunAction(m.ctx, name, arguments, comdom.ProviderDeepSeek, userID)
}

func sortedToolCalls(calls map[int]*create.DeepSeekToolCall) []create.DeepSeekToolCall {
	result := make([]create.DeepSeekToolCall, 0, len(calls))
	for _, call := range calls {
		result = append(result, *call)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Index < result[j].Index })
	return result
}

func contentString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(raw)
	}
}

func tokenUsageEvent(usage *create.DeepSeekUsage) map[string]any {
	usageMap := map[string]any{
		"input_tokens":  usage.PromptTokens,
		"output_tokens": usage.CompletionTokens,
		"total_tokens":  usage.TotalTokens,
	}
	if usage.PromptCacheHitTokens > 0 {
		usageMap["input_tokens_details"] = map[string]any{
			"cached_tokens": usage.PromptCacheHitTokens,
		}
	}
	return map[string]any{
		"type":  "token_usage",
		"usage": usageMap,
	}
}

// parseAssistResponse разбирает JSON-ответ DeepSeek; при ошибке использует текст как сообщение.
func parseAssistResponse(text string) model.AssistResponse {
	cleaned := strings.TrimSpace(text)
	if strings.HasPrefix(cleaned, "```json") {
		cleaned = strings.TrimSpace(strings.TrimPrefix(cleaned, "```json"))
	} else if strings.HasPrefix(cleaned, "```") {
		cleaned = strings.TrimSpace(strings.TrimPrefix(cleaned, "```"))
	}
	cleaned = strings.TrimSpace(strings.TrimSuffix(cleaned, "```"))

	var response model.AssistResponse
	if cleaned != "" {
		if err := json.Unmarshal([]byte(cleaned), &response); err == nil {
			if response.Message == "" && response.Action.SendFiles == nil {
				response.Message = cleaned
			}
			if response.Action.SendFiles == nil {
				response.Action.SendFiles = []model.File{}
			}
			return response
		}
		var encoded string
		if err := json.Unmarshal([]byte(cleaned), &encoded); err == nil {
			if err := json.Unmarshal([]byte(encoded), &response); err == nil {
				if response.Action.SendFiles == nil {
					response.Action.SendFiles = []model.File{}
				}
				return response
			}
		}
	}

	return model.AssistResponse{
		Message: cleaned,
		Action:  model.Action{SendFiles: []model.File{}},
	}
}
