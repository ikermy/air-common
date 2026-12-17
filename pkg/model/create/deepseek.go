package create

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/ikermy/air-common/v2/pkg/comdom"
	"github.com/ikermy/air-common/v2/pkg/comerrors"
	"github.com/ikermy/air-common/v2/pkg/mode"
)

// ============================================================================
// DEEPSEEK CHAT COMPLETIONS CLIENT
// ============================================================================

// DeepSeekAgentClient — HTTP-клиент DeepSeek Chat Completions API.
// DeepSeek совместим с OpenAI Chat Completions, но не с Responses API,
// поэтому клиент реализован отдельно от OpenAIAgentClient.
type DeepSeekAgentClient struct {
	url              string
	ctx              context.Context
	httpClient       *http.Client
	streamHTTPClient *http.Client
	keyResolver      func(userID uint64) string
}

// NewDeepSeekAgentClient создаёт клиент DeepSeek без глобального ключа.
func NewDeepSeekAgentClient(ctx context.Context) *DeepSeekAgentClient {
	return &DeepSeekAgentClient{
		url: strings.TrimRight(mode.DeepSeekBaseURL, "/"),
		ctx: ctx,
		httpClient: &http.Client{
			Timeout: 120 * time.Second,
		},
		// Без общего Timeout: TTS отдаёт аудио потоком, а ASR может
		// обрабатывать файл до 120 секунд.
		streamHTTPClient: &http.Client{},
	}
}

func (c *DeepSeekAgentClient) streamingClient() *http.Client {
	if c.streamHTTPClient != nil {
		return c.streamHTTPClient
	}
	return c.httpClient
}

// Voice и форматы DeepSeek TTS.
const (
	DeepSeekTTSVoiceStella = "stella"
	DeepSeekTTSVoiceTide   = "tide"

	DeepSeekTTSFormatPCM  = "pcm"
	DeepSeekTTSFormatWAV  = "wav"
	DeepSeekTTSFormatOpus = "opus"

	// Условные имена моделей для каталога voice_models: у DeepSeek нет
	// отдельных model_id для TTS/STT, эндпоинты фиксированные.
	DeepSeekTTSModel = "deepseek-tts"
	DeepSeekASRModel = "deepseek-asr"

	// DeepSeekTTSMaxBillingChars — лимит биллинговых символов на запрос/сессию.
	DeepSeekTTSMaxBillingChars = 10000
	// DeepSeekASRMaxBytes — лимит размера аудиофайла для /v1/tools/asr.
	DeepSeekASRMaxBytes = 8 * 1024 * 1024
)

// SetBaseURL переопределяет базовый URL (используется в тестах).
func (c *DeepSeekAgentClient) SetBaseURL(url string) {
	if url != "" {
		c.url = strings.TrimRight(url, "/")
	}
}

// SetKeyResolver устанавливает функцию-резолвер персонального API-ключа.
func (c *DeepSeekAgentClient) SetKeyResolver(fn func(userID uint64) string) {
	c.keyResolver = fn
}

func (c *DeepSeekAgentClient) resolveKey(userID uint64) string {
	if c.keyResolver != nil && userID != 0 {
		if key := c.keyResolver(userID); key != "" {
			return key
		}
	}
	return ""
}

// HasAPIKey сообщает, задан ли API-ключ пользователя.
func (c *DeepSeekAgentClient) HasAPIKey(userID uint64) bool {
	return c.resolveKey(userID) != ""
}

// DeepSeekChatMessage — сообщение в формате Chat Completions.
type DeepSeekChatMessage struct {
	Role             string             `json:"role"`
	Content          any                `json:"content,omitempty"`
	Name             string             `json:"name,omitempty"`
	ToolCalls        []DeepSeekToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string             `json:"tool_call_id,omitempty"`
	ReasoningContent string             `json:"reasoning_content,omitempty"`
}

// DeepSeekToolCall — вызов инструмента.
type DeepSeekToolCall struct {
	Index    int                  `json:"index,omitempty"`
	ID       string               `json:"id,omitempty"`
	Type     string               `json:"type,omitempty"`
	Function DeepSeekFunctionCall `json:"function"`
}

// DeepSeekFunctionCall — имя и аргументы вызова.
type DeepSeekFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// DeepSeekFunction — описание function tool.
type DeepSeekFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

// DeepSeekTool — tool в формате OpenAI Chat Completions.
type DeepSeekTool struct {
	Type     string           `json:"type"`
	Function DeepSeekFunction `json:"function"`
}

// DeepSeekChatRequest — тело запроса /chat/completions.
type DeepSeekChatRequest struct {
	Model          string                `json:"model"`
	Messages       []DeepSeekChatMessage `json:"messages"`
	Stream         bool                  `json:"stream,omitempty"`
	Tools          []DeepSeekTool        `json:"tools,omitempty"`
	ToolChoice     any                   `json:"tool_choice,omitempty"`
	ResponseFormat any                   `json:"response_format,omitempty"`
	Temperature    *float64              `json:"temperature,omitempty"`
	MaxTokens      int                   `json:"max_tokens,omitempty"`
	StreamOptions  map[string]any        `json:"stream_options,omitempty"`
}

// DeepSeekUsage — статистика токенов.
type DeepSeekUsage struct {
	PromptTokens          int `json:"prompt_tokens"`
	CompletionTokens      int `json:"completion_tokens"`
	TotalTokens           int `json:"total_tokens"`
	PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens,omitempty"`
	PromptCacheMissTokens int `json:"prompt_cache_miss_tokens,omitempty"`
}

// DeepSeekChoice — элемент choices в не-стриминговом ответе.
type DeepSeekChoice struct {
	Message      DeepSeekChatMessage `json:"message"`
	FinishReason string              `json:"finish_reason"`
}

// DeepSeekChatResponse — ответ /chat/completions.
type DeepSeekChatResponse struct {
	ID      string           `json:"id"`
	Model   string           `json:"model"`
	Choices []DeepSeekChoice `json:"choices"`
	Usage   DeepSeekUsage    `json:"usage"`
}

// DeepSeekStreamDelta — дельта стримингового чанка.
type DeepSeekStreamDelta struct {
	Role             string             `json:"role,omitempty"`
	Content          string             `json:"content,omitempty"`
	ReasoningContent string             `json:"reasoning_content,omitempty"`
	ToolCalls        []DeepSeekToolCall `json:"tool_calls,omitempty"`
}

// DeepSeekStreamChoice — элемент choices стримингового чанка.
type DeepSeekStreamChoice struct {
	Delta        DeepSeekStreamDelta `json:"delta"`
	FinishReason string              `json:"finish_reason"`
}

// DeepSeekStreamChunk — SSE-чанк стримингового ответа.
type DeepSeekStreamChunk struct {
	ID      string                 `json:"id"`
	Model   string                 `json:"model"`
	Choices []DeepSeekStreamChoice `json:"choices"`
	Usage   *DeepSeekUsage         `json:"usage,omitempty"`
}

func (c *DeepSeekAgentClient) doRequest(ctx context.Context, method, path string, body any, userID uint64) (*http.Response, error) {
	url := c.url + path

	var reqBody io.Reader
	if body != nil {
		jsonData, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal DeepSeek request: %w", err)
		}
		reqBody = bytes.NewReader(jsonData)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to create DeepSeek request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.resolveKey(userID))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, comerrors.NewProviderTransportError(comdom.ProviderDeepSeek, err)
	}
	if resp.StatusCode >= 400 {
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return nil, comerrors.NewProviderError(comdom.ProviderDeepSeek, resp.StatusCode, strings.TrimSpace(string(bodyBytes)), nil)
	}
	return resp, nil
}

// CreateChatCompletion выполняет обычный (не стриминговый) запрос.
func (c *DeepSeekAgentClient) CreateChatCompletion(ctx context.Context, userID uint64, req DeepSeekChatRequest) (*DeepSeekChatResponse, error) {
	if strings.TrimSpace(req.Model) == "" {
		return nil, fmt.Errorf("не указана модель DeepSeek")
	}
	req.Stream = false

	resp, err := c.doRequest(ctx, http.MethodPost, "/chat/completions", req, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	var result DeepSeekChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("ошибка разбора ответа DeepSeek: %w", err)
	}
	if len(result.Choices) == 0 {
		return nil, comerrors.NewProviderError(comdom.ProviderDeepSeek, http.StatusBadGateway, "DeepSeek вернул ответ без choices", nil)
	}
	return &result, nil
}

// CreateChatCompletionStream выполняет стриминговый запрос и вызывает onChunk
// для каждого SSE-события. Возвращает накопленный usage (может быть nil).
func (c *DeepSeekAgentClient) CreateChatCompletionStream(
	ctx context.Context,
	userID uint64,
	req DeepSeekChatRequest,
	onChunk func(DeepSeekStreamChunk) error,
) (*DeepSeekUsage, error) {
	if strings.TrimSpace(req.Model) == "" {
		return nil, fmt.Errorf("не указана модель DeepSeek")
	}
	req.Stream = true
	if req.StreamOptions == nil {
		req.StreamOptions = map[string]any{"include_usage": true}
	}

	resp, err := c.doRequest(ctx, http.MethodPost, "/chat/completions", req, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var usage *DeepSeekUsage
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}

		var chunk DeepSeekStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		if onChunk != nil {
			if err := onChunk(chunk); err != nil {
				return usage, err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return usage, fmt.Errorf("ошибка чтения SSE DeepSeek: %w", err)
	}
	return usage, nil
}

// DeepSeekTranscriptionResponse — ответ /v1/tools/asr.
type DeepSeekTranscriptionResponse struct {
	RequestID  string `json:"request_id"`
	Text       string `json:"text"`
	DurationMS int    `json:"duration_ms"`
}

// TranscribeAudio выполняет batch-STT через endpoint /v1/tools/asr.
// Принимает WAV (16-bit PCM) или Ogg Opus, длительность до 120 секунд.
// Потоковый (streaming) STT DeepSeek не поддерживает.
func (c *DeepSeekAgentClient) TranscribeAudio(ctx context.Context, userID uint64, audioData []byte, fileName string) (string, error) {
	if len(audioData) == 0 {
		return "", fmt.Errorf("пустые аудиоданные")
	}
	if len(audioData) > DeepSeekASRMaxBytes {
		return "", fmt.Errorf("аудиофайл превышает лимит DeepSeek ASR: %d байт (максимум %d)", len(audioData), DeepSeekASRMaxBytes)
	}
	if strings.TrimSpace(fileName) == "" {
		fileName = "audio.wav"
	}

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile("file", fileName)
	if err != nil {
		return "", fmt.Errorf("создание multipart file: %w", err)
	}
	if _, err := part.Write(audioData); err != nil {
		return "", fmt.Errorf("запись аудиоданных: %w", err)
	}
	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("закрытие multipart: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/v1/tools/asr", &buf)
	if err != nil {
		return "", fmt.Errorf("создание запроса DeepSeek ASR: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.resolveKey(userID))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Accept", "application/json")

	resp, err := c.streamingClient().Do(req)
	if err != nil {
		return "", comerrors.NewProviderTransportError(comdom.ProviderDeepSeek, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return "", comerrors.NewProviderError(comdom.ProviderDeepSeek, resp.StatusCode, strings.TrimSpace(string(bodyBytes)), nil)
	}

	var result DeepSeekTranscriptionResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("ошибка разбора ответа DeepSeek ASR: %w", err)
	}
	return result.Text, nil
}

// DeepSeekTTSRequest — тело запроса POST /v1/tools/tts.
type DeepSeekTTSRequest struct {
	Text   string `json:"text"`
	Voice  string `json:"voice,omitempty"`
	Format string `json:"format,omitempty"`
}

// DeepSeekBillingChars считает биллинговые символы DeepSeek TTS:
// китайский иероглиф — 2, остальные символы — 1.
func DeepSeekBillingChars(text string) int {
	total := 0
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			total += 2
		} else {
			total++
		}
	}
	return total
}

func (r DeepSeekTTSRequest) normalized(allowWAV bool) (DeepSeekTTSRequest, error) {
	text := strings.TrimSpace(r.Text)
	if text == "" {
		return DeepSeekTTSRequest{}, fmt.Errorf("текст для DeepSeek TTS обязателен")
	}
	if chars := DeepSeekBillingChars(text); chars > DeepSeekTTSMaxBillingChars {
		return DeepSeekTTSRequest{}, fmt.Errorf("текст превышает лимит DeepSeek TTS: %d из %d символов", chars, DeepSeekTTSMaxBillingChars)
	}

	voice := strings.ToLower(strings.TrimSpace(r.Voice))
	if voice == "" {
		voice = DeepSeekTTSVoiceStella
	}
	if voice != DeepSeekTTSVoiceStella && voice != DeepSeekTTSVoiceTide {
		return DeepSeekTTSRequest{}, fmt.Errorf("голос %q не поддерживается DeepSeek TTS (доступны %s, %s)", r.Voice, DeepSeekTTSVoiceStella, DeepSeekTTSVoiceTide)
	}

	format := strings.ToLower(strings.TrimSpace(r.Format))
	if format == "" {
		format = DeepSeekTTSFormatPCM
	}
	switch format {
	case DeepSeekTTSFormatPCM:
	case DeepSeekTTSFormatWAV:
		if !allowWAV {
			return DeepSeekTTSRequest{}, fmt.Errorf("DeepSeek TTS streaming поддерживает только формат %s", DeepSeekTTSFormatPCM)
		}
	default:
		return DeepSeekTTSRequest{}, fmt.Errorf("формат %q не поддерживается DeepSeek TTS по HTTP (доступны %s, %s)", r.Format, DeepSeekTTSFormatPCM, DeepSeekTTSFormatWAV)
	}

	return DeepSeekTTSRequest{Text: text, Voice: voice, Format: format}, nil
}

func (c *DeepSeekAgentClient) openTTS(ctx context.Context, userID uint64, req DeepSeekTTSRequest) (*http.Response, DeepSeekTTSRequest, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, DeepSeekTTSRequest{}, fmt.Errorf("формирование запроса DeepSeek TTS: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/v1/tools/tts", bytes.NewReader(raw))
	if err != nil {
		return nil, DeepSeekTTSRequest{}, fmt.Errorf("создание запроса DeepSeek TTS: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.resolveKey(userID))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "audio/*")

	resp, err := c.streamingClient().Do(httpReq)
	if err != nil {
		return nil, DeepSeekTTSRequest{}, comerrors.NewProviderTransportError(comdom.ProviderDeepSeek, err)
	}
	if resp.StatusCode >= 400 {
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return nil, DeepSeekTTSRequest{}, comerrors.NewProviderError(comdom.ProviderDeepSeek, resp.StatusCode, strings.TrimSpace(string(bodyBytes)), nil)
	}
	return resp, req, nil
}

// SynthesizeSpeech выполняет batch-синтез через POST /v1/tools/tts.
// Поддерживаются pcm (16-bit mono 24 kHz) и wav; аудио возвращается потоком,
// вызывающий обязан закрыть ReadCloser.
func (c *DeepSeekAgentClient) SynthesizeSpeech(ctx context.Context, userID uint64, req DeepSeekTTSRequest) (io.ReadCloser, string, error) {
	normalized, err := req.normalized(true)
	if err != nil {
		return nil, "", err
	}
	resp, normalized, err := c.openTTS(ctx, userID, normalized)
	if err != nil {
		return nil, "", err
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" || !strings.HasPrefix(strings.ToLower(contentType), "audio/") {
		contentType = "audio/pcm"
		if normalized.Format == DeepSeekTTSFormatWAV {
			contentType = "audio/wav"
		}
	}
	return resp.Body, contentType, nil
}

// SynthesizeSpeechStream синтезирует речь через POST /v1/tools/tts (pcm) и
// отдаёт сырой PCM16-поток чанками, выровненными по границе сэмпла.
// Канал закрывается по завершении ответа или отмене контекста.
func (c *DeepSeekAgentClient) SynthesizeSpeechStream(ctx context.Context, userID uint64, req DeepSeekTTSRequest) (<-chan []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req.Format = DeepSeekTTSFormatPCM
	normalized, err := req.normalized(false)
	if err != nil {
		return nil, err
	}
	resp, _, err := c.openTTS(ctx, userID, normalized)
	if err != nil {
		return nil, err
	}

	out := make(chan []byte, 16)
	go func() {
		defer close(out)
		defer func() { _ = resp.Body.Close() }()
		buf := make([]byte, 8192)
		var carry byte
		hasCarry := false
		emit := func(data []byte) bool {
			if len(data) == 0 {
				return true
			}
			chunk := make([]byte, len(data))
			copy(chunk, data)
			select {
			case out <- chunk:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				data := buf[:n]
				if hasCarry {
					aligned := make([]byte, 0, len(data)+1)
					aligned = append(aligned, carry)
					aligned = append(aligned, data...)
					data = aligned
					hasCarry = false
				}
				if len(data)%2 != 0 {
					carry = data[len(data)-1]
					hasCarry = true
					data = data[:len(data)-1]
				}
				if !emit(data) {
					return
				}
			}
			if readErr != nil {
				return
			}
		}
	}()
	return out, nil
}

// ============================================================================
// UNIVERSAL MODEL INTEGRATION
// ============================================================================

// createDeepSeekModel создаёт запись модели DeepSeek. Внешних ресурсов
// (assistant/vector store) у DeepSeek нет — конфигурация хранится в БД.
func (m *UniversalModel) createDeepSeekModel(_ uint64, modelData *comdom.UniversalModelData, _ []comdom.Ids) (comdom.UMCR, error) {
	if modelData == nil || modelData.UseModelName == nil || modelData.UseModelName.GptType == nil ||
		strings.TrimSpace(modelData.UseModelName.GptType.Name) == "" {
		return comdom.UMCR{}, fmt.Errorf("не указана модель DeepSeek")
	}
	return comdom.UMCR{
		AssistID: modelData.UseModelName.GptType.Name,
		AllIds:   nil,
		Provider: comdom.ProviderDeepSeek,
	}, nil
}

func (m *UniversalModel) deleteDeepSeekModel(_ uint64, _ *comdom.UserModelRecord, _ bool, progressCallback func(string)) error {
	if progressCallback != nil {
		progressCallback("Модель DeepSeek удалена")
	}
	return nil
}

func (m *UniversalModel) updateDeepSeekModelInPlace(userID uint64, existing, updated *comdom.UniversalModelData) error {
	record, err := m.db.GetModelByProviderAnyStatus(userID, comdom.ProviderDeepSeek)
	if err != nil {
		return fmt.Errorf("ошибка получения записи модели DeepSeek: %w", err)
	}
	if record == nil {
		return fmt.Errorf("запись модели DeepSeek не найдена")
	}
	umcr := comdom.UMCR{
		AssistID: record.AssistId,
		AllIds:   record.AllIds,
		Provider: comdom.ProviderDeepSeek,
	}
	return m.SaveModel(userID, umcr, updated)
}
