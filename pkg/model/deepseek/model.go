package deepseek

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ikermy/air-common/v2/pkg/com"
	"github.com/ikermy/air-common/v2/pkg/comdb"
	"github.com/ikermy/air-common/v2/pkg/comdom"
	"github.com/ikermy/air-common/v2/pkg/mode"
	"github.com/ikermy/air-common/v2/pkg/model"
	"github.com/ikermy/air-common/v2/pkg/model/create"
	"github.com/ikermy/air-common/v2/pkg/model/provider_catalog"
)

type DB = comdb.Exterior

// Model управляет текстовыми моделями DeepSeek и респондентами.
// DeepSeek не поддерживает native realtime/TTS/embeddings; batch-STT
// доступен через /v1/tools/asr (без streaming).
type Model struct {
	ctx            context.Context
	cancel         context.CancelFunc
	client         *create.DeepSeekAgentClient
	db             DB
	responders     sync.Map // respId -> *DeepSeekRespModel
	waitChannels   sync.Map
	dialogCache    sync.Map // dialogID -> *DialogCache
	UserModelTTl   time.Duration
	actionHandler  model.ActionHandler
	universalModel *create.UniversalModel
	shutdownOnce   sync.Once
	dialogSaver    model.DialogSaver
}

func (m *Model) SetDialogSaver(saver model.DialogSaver) { m.dialogSaver = saver }

// SetUniversalModel устанавливает UniversalModel для чтения конфигурации модели.
func (m *Model) SetUniversalModel(um *create.UniversalModel) { m.universalModel = um }

// DeepSeekRespModel — респондент провайдера DeepSeek.
type DeepSeekRespModel struct {
	Ctx         context.Context
	Cancel      context.CancelFunc
	Chan        *model.Ch
	ChanMap     map[uint64]*model.Ch
	TTL         time.Time
	Assist      model.Assistant
	RespName    string
	Services    Services
	AgentConfig *AgentConfig
}

// GetChannel реализует model.ChannelProvider.
func (r *DeepSeekRespModel) GetChannel() *model.Ch { return r.Chan }

// GetChannelMap реализует model.ChannelProvider.
func (r *DeepSeekRespModel) GetChannelMap() map[uint64]*model.Ch { return r.ChanMap }

// AgentConfig — конфигурация агента DeepSeek, загруженная из БД.
type AgentConfig struct {
	ModelId      uint64
	ModelName    string
	SystemPrompt string
	Tools        []create.DeepSeekTool
	Operator     bool
	MetaAction   string
	Search       bool
}

// DialogCache кэширует историю диалога в памяти.
type DialogCache struct {
	dialogID uint64
	Messages []create.DeepSeekChatMessage
	ExpireAt time.Time
}

type Services struct {
	Listener   atomic.Bool
	Respondent atomic.Bool
}

// New создаёт провайдер DeepSeek.
func New(parent context.Context, d DB, actionHandler model.ActionHandler) *Model {
	ctx, cancel := context.WithCancel(parent)

	client := create.NewDeepSeekAgentClient(ctx)
	client.SetKeyResolver(func(userID uint64) string {
		if key, err := d.GetUserAPIKey(userID, comdom.ProviderDeepSeek); err == nil {
			return key
		}
		return ""
	})

	m := &Model{
		ctx:           ctx,
		cancel:        cancel,
		client:        client,
		db:            d,
		UserModelTTl:  mode.GetUserModeTTL(),
		actionHandler: actionHandler,
	}
	go m.periodicFlush()
	return m
}

// NewAsRouterOption создаёт DeepSeek модель как опцию ModelRouter.
func NewAsRouterOption() model.RouterOption {
	return func(r *model.Router, ctx context.Context, db model.DB) error {
		deepseekDB, ok := db.(DB)
		if !ok {
			return fmt.Errorf("DB не соответствует интерфейсу deepseek.DB")
		}
		actionHandler := model.NewUniversalActionHandler(ctx)
		m := New(ctx, deepseekDB, actionHandler)
		m.SetDialogSaver(r.DialogSaver())
		return model.WithDeepSeekModel(m)(r, ctx, db)
	}
}

// NewMessage реализует model.Inter.
func (m *Model) NewMessage(operator model.Operator, msgType string, content *model.AssistResponse, name *string, files ...model.FileUpload) model.Message {
	msg := model.Message{
		Operator:  operator,
		Type:      msgType,
		Files:     files,
		Timestamp: time.Now(),
	}
	if content != nil {
		msg.Content = *content
	}
	if name != nil {
		msg.Name = *name
	}
	return msg
}

// GetFileAsReader загружает файл по URL. У DeepSeek нет файлового API.
func (m *Model) GetFileAsReader(_ uint64, url string) (io.Reader, error) {
	if strings.TrimSpace(url) == "" {
		return nil, fmt.Errorf("не указан URL файла")
	}
	req, err := http.NewRequestWithContext(m.ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("ошибка подготовки запроса загрузки файла: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ошибка загрузки файла по URL: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("ошибка HTTP при загрузке файла: %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// GetOrSetRespGPT получает или создаёт респондента.
func (m *Model) GetOrSetRespGPT(assist model.Assistant, dialogID, respId uint64, respName string) (*model.RespModel, error) {
	if val, ok := m.responders.Load(respId); ok {
		respModel := val.(*DeepSeekRespModel)
		respModel.TTL = time.Now().Add(m.UserModelTTl)
		respModel.Assist = assist
		respModel.RespName = respName

		if respModel.ChanMap == nil {
			respModel.ChanMap = make(map[uint64]*model.Ch)
		}
		if _, exists := respModel.ChanMap[dialogID]; !exists {
			newCh := &model.Ch{
				DialogID: dialogID,
				TxCh:     make(chan model.Message, create.TxChanBuffer),
				RxCh:     make(chan model.Message, create.RxChanBuffer),
			}
			respModel.ChanMap[dialogID] = newCh
			respModel.Chan = newCh
		}
		return m.convertToModelRespModel(respModel), nil
	}

	ctx, cancel, ch, ttl := model.CreateBaseResponder(m.ctx, m.UserModelTTl, assist, dialogID, respName)
	resp := &DeepSeekRespModel{
		Ctx:      ctx,
		Cancel:   cancel,
		Chan:     ch,
		ChanMap:  map[uint64]*model.Ch{dialogID: ch},
		TTL:      ttl,
		Assist:   assist,
		RespName: respName,
		Services: Services{},
	}
	if err := m.loadAgentConfig(assist.UserID, resp); err != nil {
		cancel()
		return nil, fmt.Errorf("ошибка загрузки конфигурации агента DeepSeek: %w", err)
	}

	m.responders.Store(respId, resp)
	model.NotifyWaitChannels(&m.waitChannels, respId)
	return m.convertToModelRespModel(resp), nil
}

// loadAgentConfig загружает промпт, tools и имя модели из БД/MCP.
func (m *Model) loadAgentConfig(userID uint64, respModel *DeepSeekRespModel) error {
	apiKey, err := m.db.GetUserAPIKey(userID, comdom.ProviderDeepSeek)
	if err != nil {
		return fmt.Errorf("ошибка получения DeepSeek API-ключа для пользователя %d: %w", userID, err)
	}
	if m.client == nil || strings.TrimSpace(apiKey) == "" {
		return fmt.Errorf("DeepSeek API ключ не настроен для пользователя %d: добавьте персональный ключ через настройки", userID)
	}

	userModels, err := m.db.GetAllUserModels(userID)
	if err != nil {
		return fmt.Errorf("ошибка получения моделей пользователя: %w", err)
	}
	var found *comdom.UserModelRecord
	for i := range userModels {
		if userModels[i].Provider == comdom.ProviderDeepSeek {
			found = &userModels[i]
			break
		}
	}
	if found == nil {
		return fmt.Errorf("модель DeepSeek не найдена для userID %d", userID)
	}

	modelName := strings.TrimSpace(found.AssistId)
	if modelName == "" {
		defData, err := m.db.DefaultProvidersModels(comdom.ProviderDeepSeek.String())
		if err != nil {
			return fmt.Errorf("имя модели DeepSeek не задано и получить модель по умолчанию не удалось: %w", err)
		}
		modelName = defData.GeneralModelName
	}

	config := AgentConfig{
		ModelId:   found.ModelId,
		ModelName: modelName,
	}

	compressedData, _, err := m.db.ReadUserModelByProvider(userID, comdom.ProviderDeepSeek)
	if err != nil {
		return fmt.Errorf("ошибка чтения данных модели DeepSeek: %w", err)
	}
	if compressedData != nil {
		if m.universalModel == nil {
			return fmt.Errorf("UniversalModel не установлен, невозможно загрузить данные модели для пользователя %d", userID)
		}
		modelData, decompressErr := m.universalModel.DecompressModelData(compressedData, nil)
		if decompressErr != nil {
			return fmt.Errorf("ошибка распаковки данных модели DeepSeek: %w", decompressErr)
		}
		config.SystemPrompt = strings.TrimSpace(modelData.Prompt)
		config.Operator = modelData.Operator
		config.MetaAction = modelData.MetaAction
		config.Search = modelData.Search
	}

	if mcpProvider, ok := m.actionHandler.(model.MCPConfigProvider); ok {
		if hint, fetchErr := mcpProvider.FetchSystemPrompt(m.ctx, userID, comdom.ProviderDeepSeek); fetchErr == nil && hint != "" {
			config.SystemPrompt = strings.TrimSpace(config.SystemPrompt + "\n\n" + hint)
		}
		if tools, fetchErr := mcpProvider.FetchToolsList(m.ctx, userID, comdom.ProviderDeepSeek); fetchErr == nil {
			for _, t := range tools {
				config.Tools = append(config.Tools, create.DeepSeekTool{
					Type: "function",
					Function: create.DeepSeekFunction{
						Name:        t.Name,
						Description: t.Description,
						Parameters:  t.InputSchema,
					},
				})
			}
		}
	}

	// DeepSeek поддерживает только json_object, поэтому схема ответа
	// передаётся модели текстом в системном промпте.
	schema, _ := json.Marshal(create.ParseModelSchemaJSON(true))
	schemaInstruction := "IMPORTANT: Always respond with a single valid JSON object " +
		"matching this schema. Do not wrap it in markdown or add explanations:\n" + string(schema)
	if config.SystemPrompt == "" {
		config.SystemPrompt = schemaInstruction
	} else {
		config.SystemPrompt += "\n\n" + schemaInstruction
	}

	respModel.AgentConfig = &config
	respModel.Assist.AssistId = found.AssistId
	return nil
}

// GetCh получает канал по respId.
func (m *Model) GetCh(respId uint64) (*model.Ch, error) {
	return model.GetChannel(
		respId,
		m.ctx,
		&m.waitChannels,
		&m.responders,
		func(val any) (*model.Ch, error) {
			return model.ExtractChannelWithPriority(val.(*DeepSeekRespModel))
		},
	)
}

// GetRespIdByDialogID получает respId по dialogID.
func (m *Model) GetRespIdByDialogID(dialogID uint64) (uint64, error) {
	return model.GetRespIdBydialogIDUniversal(dialogID, &m.responders)
}

// SaveAllContextDuringExit — история хранится в БД, сохранять нечего.
func (m *Model) SaveAllContextDuringExit() {}

// CleanDialogData очищает данные диалога.
func (m *Model) CleanDialogData(dialogID uint64) {
	respId, err := m.GetRespIdByDialogID(dialogID)
	if err != nil {
		return
	}
	if value, ok := m.responders.Load(respId); ok {
		respModel := value.(*DeepSeekRespModel)
		if respModel.Cancel != nil {
			respModel.Cancel()
		}
		m.responders.Delete(respId)
	}
	m.dialogCache.Delete(dialogID)
}

// DeleteTempFile — у DeepSeek нет временных файлов.
func (m *Model) DeleteTempFile(_ uint64, _ string) error { return nil }

// TranscribeAudio выполняет batch-STT через DeepSeek /v1/tools/asr.
// Поддерживаются WAV (16-bit PCM) и Ogg Opus, до 120 секунд; streaming нет.
func (m *Model) TranscribeAudio(userID uint64, audioData []byte, fileName string) (string, error) {
	if m.client == nil {
		return "", fmt.Errorf("DeepSeek клиент не инициализирован")
	}
	text, err := m.client.TranscribeAudio(m.ctx, userID, audioData, fileName)
	if err != nil {
		return "", fmt.Errorf("ошибка транскрипции DeepSeek: %w", err)
	}
	return text, nil
}

// CleanUp запускает фоновую очистку.
func (m *Model) CleanUp() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			m.cleanupExpiredResponders()
			model.CleanupWaitChannelsUniversal(&m.waitChannels, &m.responders)
		case <-m.ctx.Done():
			return
		}
	}
}

// DisconnectUser завершает все сессии пользователя.
func (m *Model) DisconnectUser(userID uint64) {
	m.responders.Range(func(key, value any) bool {
		respModel := value.(*DeepSeekRespModel)
		if respModel.Assist.UserID == userID {
			if respModel.Cancel != nil {
				respModel.Cancel()
			}
			m.responders.Delete(key)
		}
		return true
	})
}

// InvalidateUserAgentConfigCache инвалидирует кэш конфигурации пользователя.
func (m *Model) InvalidateUserAgentConfigCache(userID uint64) {
	m.responders.Range(func(key, value any) bool {
		respModel := value.(*DeepSeekRespModel)
		if respModel.Assist.UserID == userID {
			m.responders.Delete(key)
		}
		return true
	})
}

// Shutdown корректно завершает работу провайдера.
func (m *Model) Shutdown(shutCh chan<- com.LogMsg) {
	m.shutdownOnce.Do(func() {
		shutCh <- com.LogMsg{Msg: "начало shutdown", Mod: "DeepSeekModel", Log: 0, UID: 0}
	})
	m.responders.Range(func(key, value any) bool {
		if respModel, ok := value.(*DeepSeekRespModel); ok && respModel.Cancel != nil {
			respModel.Cancel()
		}
		return true
	})
	if m.cancel != nil {
		m.cancel()
	}
	shutCh <- com.LogMsg{Msg: "shutdown завершен", Mod: "DeepSeekModel", Log: 0, UID: 0}
}

// UpdateModelsListByProvider синхронизирует каталог моделей DeepSeek.
func (m *Model) UpdateModelsListByProvider(ctx context.Context, union comdom.Union, apiKey string) ([]comdom.ProviderModel, error) {
	if union.Provider != comdom.ProviderDeepSeek {
		return nil, fmt.Errorf("неверный провайдер для DeepSeek модели: %s", union.Provider.String())
	}
	res, err := provider_catalog.SyncProviderModels(ctx, m.db, union, apiKey)
	return res.Models, err
}

func (m *Model) convertToModelRespModel(internal *DeepSeekRespModel) *model.RespModel {
	return &model.RespModel{
		Ctx:      internal.Ctx,
		Cancel:   internal.Cancel,
		Chan:     internal.ChanMap,
		TTL:      internal.TTL,
		Assist:   internal.Assist,
		RespName: internal.RespName,
		Services: model.Services{
			Listener:   &internal.Services.Listener,
			Respondent: &internal.Services.Respondent,
		},
	}
}

func (m *Model) getOrCreateDialogCache(dialogID uint64) *DialogCache {
	expireAt := time.Now().Add(create.DialogLiveTimeout)
	if cacheIface, ok := m.dialogCache.Load(dialogID); ok {
		cache := cacheIface.(*DialogCache)
		cache.ExpireAt = expireAt
		return cache
	}
	cache := &DialogCache{dialogID: dialogID, Messages: []create.DeepSeekChatMessage{}, ExpireAt: expireAt}
	m.dialogCache.Store(dialogID, cache)
	return cache
}

func (m *Model) addMessageToCache(dialogID uint64, message create.DeepSeekChatMessage) {
	cache := m.getOrCreateDialogCache(dialogID)
	cache.Messages = append(cache.Messages, message)
	maxMessages := int(create.DialogHistoryLimit)
	if len(cache.Messages) > maxMessages {
		cache.Messages = cache.Messages[len(cache.Messages)-maxMessages:]
	}
}

func (m *Model) cleanupExpiredResponders() {
	now := time.Now()
	m.responders.Range(func(key, value any) bool {
		respModel := value.(*DeepSeekRespModel)
		if now.After(respModel.TTL) {
			if respModel.Cancel != nil {
				respModel.Cancel()
			}
			m.responders.Delete(key)
		}
		return true
	})
}

// periodicFlush очищает истёкшие кэши и респонденты.
func (m *Model) periodicFlush() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			now := time.Now()
			m.dialogCache.Range(func(key, value any) bool {
				cache := value.(*DialogCache)
				if now.After(cache.ExpireAt) {
					m.dialogCache.Delete(key)
				}
				return true
			})
			m.responders.Range(func(key, value any) bool {
				respModel := value.(*DeepSeekRespModel)
				if now.After(respModel.TTL) {
					if respModel.Cancel != nil {
						respModel.Cancel()
					}
					m.responders.Delete(key)
				}
				return true
			})
		case <-m.ctx.Done():
			return
		}
	}
}
