# План интеграции провайдера DeepSeek

## 1. Границы и целевая функциональность (MVP)

DeepSeek подключается как **LLM-провайдер с batch-STT и batch-TTS**:

- Поддерживается: `CapabilityLLM` — обычный запрос, streaming, история диалога, system prompt, tool/function calling, JSON-ответ.
- Поддерживается: `CapabilitySTT` — batch-распознавание через `/v1/tools/asr` (WAV 16-bit PCM или Ogg Opus, до 120 секунд / 8 МБ, язык определяется автоматически). Streaming-STT нет.
- Поддерживается: `CapabilityTTS` — batch-синтез через `/v1/tools/tts` (pcm 16-bit mono 24 кГц или wav; голоса `stella`/`tide`; до 10 000 биллинговых символов; русского языка нет). WebSocket-клиент потокового TTS пока не реализован.
- Не поддерживается нативно: `Realtime`, `VoiceClone`, `Music`, `SpeechToSpeech`.
- Голосовой каскад: **ElevenLabs STT → DeepSeek LLM → ElevenLabs/DeepSeek TTS** или активный DeepSeek STT → DeepSeek LLM → ElevenLabs/DeepSeek TTS.
- RAG/эмбеддинги: у DeepSeek нет embeddings API. В MVP RAG отключается; позже можно сделать fallback на OpenAI embeddings.
- Нативное realtime-аудио возвращает явную ошибку «не поддерживается», а не падает; batch-STT работает.

Ключевое техническое отличие: текущий OpenAI-провайдер использует **Responses API** (`/responses`), а DeepSeek — **Chat Completions API** (`/chat/completions`). Поэтому переиспользовать `pkg/model/openai` напрямую нельзя, нужен отдельный клиент.

---

## 2. Доменный слой: `pkg/comdom`

**Файл:** `pkg/comdom/provider.go`

1. Добавить константу:

   ```go
   ProviderDeepSeek ProviderType = 5
   ```

2. Добавить `"deepseek"` в `String()` и `FromString()`.
3. Добавить в `AllProviders` и `AllLLMProviders`.
4. В `Capabilities()`:

   ```go
   case ProviderDeepSeek:
       return []Capability{CapabilityLLM, CapabilitySTT}
   ```

5. Обновить комментарий про числовые ID `1..4` → `1..5` (`UnmarshalJSON`, строка ~56).

**Тесты:** `pkg/comdom/provider_json_test.go`, `domain_test.go` — строковый/числовой парсинг, `IsLLM()`, отсутствие голосовых capability.

---

## 3. База данных и миграции

### 3.1. Новая миграция

Создать `pkg/migrate/migrations/000016_deepseek_provider.up.sql` и `.down.sql`.

Up:

```sql
INSERT INTO model_providers (Id, Name, Code, IsActive)
VALUES (5, 'deepseek', 'deepseek', 1)
ON DUPLICATE KEY UPDATE Name = VALUES(Name), Code = VALUES(Code);

INSERT INTO gpt_models (Provider, IsDefault, Name)
SELECT 5, 1, 'deepseek-chat'
WHERE NOT EXISTS (
    SELECT 1 FROM gpt_models WHERE Provider = 5 AND Name = 'deepseek-chat'
);

INSERT INTO gpt_models (Provider, IsDefault, Name)
SELECT 5, 0, 'deepseek-reasoner'
WHERE NOT EXISTS (
    SELECT 1 FROM gpt_models WHERE Provider = 5 AND Name = 'deepseek-reasoner'
);
```

Down: удалить `gpt_models` и `model_providers` для `Id=5`.

Важно: `Name` должен быть именно `"deepseek"`, потому что `DefaultProvidersModels` ищет по `mp.Name = provider.String()`.

Миграцию применить и к primary, и к reference DB (шардирование/кэш каталога).

### 3.2. Исправить `DefaultProvidersModels`

**Файл:** `pkg/comdb/model.go:598`

Сейчас запрос использует `INNER JOIN realtime_models`, из-за чего провайдер без realtime-моделей не сможет получить default-модель. Заменить на `LEFT JOIN realtime_models` и обрабатывать `NULL` в `RealtimeModelId/Name`.

Это обязательное изменение для любого text-only провайдера, включая DeepSeek.

### 3.3. Защита от realtime для text-only провайдера

- `pkg/comdb/provider.go:228` (`SyncProviderModels`): если `union.ModelType.IsRealtime()` и `!union.Provider.Supports(comdom.CapabilityRealtime)` — возвращать ошибку.
- `pkg/model/router.go` (`syncProviderModelsCatalog`, ~1062): не синхронизировать realtime-каталог для DeepSeek.
- `pkg/model/create/universal_model.go:128` (`SaveModel`): если `data.Realtime == true` для провайдера без realtime — отклонять или принудительно ставить `false`.

---

## 4. Каталог моделей

**Файл:** `pkg/mode/constants.go`

Добавить:

```go
DeepSeekBaseURL = "https://api.deepseek.com"
```

Желательно поддержать env-override для тестов и приватных инсталляций.

**Файл:** `pkg/model/provider_catalog/client.go`

1. Добавить поле `DeepSeekBaseURL string` для тестового override.
2. В `FetchModelNames` добавить `case comdom.ProviderDeepSeek`.
3. Реализовать `fetchDeepSeekModels`:
   - `GET {base}/models`
   - `Authorization: Bearer <key>`
   - парсинг такой же, как у OpenAI (`data[].id`).
4. Для `ModelType.IsRealtime()` — возвращать ошибку «DeepSeek не поддерживает realtime».

**Тест:** mock HTTP-сервер, проверка списка и ошибок 401/429/5xx.

---

## 5. Клиент create-слоя

**Новый файл:** `pkg/model/create/deepseek.go`

Реализовать `DeepSeekAgentClient`:

- `url`, `ctx`, `httpClient`, `keyResolver`.
- `SetKeyResolver`, `resolveKey`, `HasAPIKey`.
- `ListModels(ctx, userID)`.
- `CreateChatCompletion(...)` — non-streaming.
- `CreateChatCompletionStream(...)` — SSE.
- Маппинг:
  - `messages`: system/user/assistant/tool;
  - `tools` / `tool_choice`;
  - `response_format: {"type": "json_object"}`;
  - `temperature`, `max_tokens`;
  - usage: `prompt_tokens`, `completion_tokens`, `prompt_cache_hit_tokens`.
- Ошибки через `comerrors.NewProviderError/NewProviderTransportError` с `comdom.ProviderDeepSeek`.

**Файлы:**

- `pkg/model/create/universal.go` — добавить поле `deepseekClient *DeepSeekAgentClient`.
- `pkg/model/create/universal_model.go`:
  - в `New()` инициализировать клиент и `SetKeyResolver` на `ProviderDeepSeek`;
  - в `CreateModel` добавить `case comdom.ProviderDeepSeek`.
- `pkg/model/create/model_storage.go`:
  - `DeleteModel`: `case ProviderDeepSeek` → `deleteDeepSeekModel`;
  - `UpdateModelEveryWhere`: `case ProviderDeepSeek` → `updateDeepSeekModelInPlace`.

`createDeepSeekModel` может быть почти как `createModel` для OpenAI:

```go
return comdom.UMCR{
    AssistID: modelData.UseModelName.GptType.Name,
    AllIds:   nil,
    Provider: comdom.ProviderDeepSeek,
}, nil
```

Никаких внешних ассистентов/vector store создавать не нужно.

---

## 6. Новый пакет провайдера `pkg/model/deepseek`

Структура по образцу `pkg/model/google` (универсальные `model.RespModel` + SSE), но wire-формат — Chat Completions.

### 6.1. `model.go`

- `type Model struct` с `ctx`, `cancel`, `client`, `db`, `responders`, `waitChannels`, `dialogCache`, `actionHandler`, `universalModel`, `dialogSaver`.
- `New(parent, db, actionHandler)`.
- `NewAsRouterOption()` → `model.WithDeepSeekModel`.
- `SetUniversalModel`, `SetDialogSaver`.
- Реализовать весь `model.Inter`:
  - `NewMessage`
  - `GetFileAsReader` — обычный HTTP GET; префикс `deepseek_file:` не нужен.
  - `GetOrSetRespGPT`
  - `GetCh`
  - `GetRespIdByDialogID`
  - `SaveAllContextDuringExit`
  - `Request`
  - `RequestStreaming`
  - `CleanDialogData`
  - `DeleteTempFile` — вернуть `nil` или явную ошибку.
  - `TranscribeAudio` — batch-STT через `DeepSeekAgentClient.TranscribeAudio` (`/v1/tools/asr`).
  - `CleanUp`
  - `DisconnectUser`
  - `InvalidateUserAgentConfigCache`
  - `Shutdown`
  - `UpdateModelsListByProvider` — через `provider_catalog.SyncProviderModels`.

### 6.2. `request.go`

- `Request` — через `StreamingToSync`, как у Google.
- `RequestStreaming`:
  - собрать историю диалога;
  - загрузить конфиг активной модели DeepSeek;
  - отправить `POST /chat/completions` с `stream: true`;
  - распарсить SSE `data:` чанки;
  - вызывать `onDelta(text, false)`, в конце — `onDelta(..., true)`;
  - обработать `tool_calls`, выполнить через `actionHandler`, добавить `tool`-сообщения и повторить запрос;
  - ограничить глубину tool-цикла (`MaxFunctionCalls`).
- JSON-режим: DeepSeek поддерживает `json_object`, но не `json_schema`. Схему ответа передавать в system prompt, после ответа валидировать и делать один retry при ошибке.
- RAG: в MVP не вызывать embeddings; оставить точку расширения.

### 6.3. `manager.go`

- `CreateModel` — делегировать в `create.UniversalModel`.
- `UploadDocumentWithEmbedding`, `SearchSimilarDocuments`, `DeleteDocument`, `ListUserDocuments` — возвращать явные ошибки «DeepSeek не поддерживает эмбеддинги» (или позже — fallback).
- `UpdateModelsListByProvider`.

### 6.4. Ограничения

- `RealtimeProvider` не реализовывать.
- `RealtimeTranscriptionProvider` не реализовывать.
- Изображения/файлы в запросе: DeepSeek Chat API текстовый. Либо отклонять с понятной ошибкой, либо извлекать текст заранее на уровне вызывающего кода.

---

## 7. Роутер `pkg/model/router.go`

Добавить DeepSeek во все места, где сейчас перечислены OpenAI/Mistral/Google:

1. Поле:

   ```go
   deepseek Inter
   ```

2. `WithDeepSeekModel(model Inter) RouterOption`.
3. `HasDeepSeek()`.
4. `GetAvailableProviders()`.
5. `forEachProvider()`.
6. `getModel()` — `case comdom.ProviderDeepSeek`.
7. `GetProviderModel()`.
8. `GetCh()`, `GetRespIdByDialogID()`, `Request()`, `RequestStreaming()` — добавить в циклы.
9. `GetActiveUserManager()` — вернуть `r.deepseek` (без type assertion к специализированному менеджеру).
10. `NewModelRouter()` — обновить проверку «ни один провайдер не инициализирован» и сообщение.
11. `UploadFileToProvider`, `DeleteFileFromProvider`, `AddFileFromProvider` — `case ProviderDeepSeek` с явной ошибкой.
12. `UploadDocumentWithEmbedding`, `SearchSimilarDocuments`, `DeleteDocument`, `ListUserDocuments` — DeepSeek не поддерживает, вернуть понятную ошибку.

Каскад менять не нужно: `pkg/model/realtime_cascade.go:311` использует `GetActiveUserManager` и `RequestStreaming`, поэтому DeepSeek автоматически станет LLM-звеном каскада.

`GetRealtimeProvider` для DeepSeek вернёт `false` без каскада — это ожидаемо.

---

## 8. API, capability и документация

- `Router.GetProviderCapabilities()` уже строится из `comdom.AllProviders`, поэтому DeepSeek автоматически появится как `{"deepseek":["llm","tts","stt"]}`.
- `ProvidersWithApiKeys` также автоматически подхватит DeepSeek через `AllProviders`.
- Проверить API создания модели: при `Realtime=false` DeepSeek не должен требовать realtime-модель.
- Обновить:
  - `README.md`, `README.ru.md` — список провайдеров, схема архитектуры, пример `deepseek.NewAsRouterOption()`;
  - `docs/air_prod.sql` — эталонные строки `model_providers`/`gpt_models` (или регенерировать дамп);
  - `docs/production-migration-plan.md` — reference-таблицы.

---

## 9. Тесты

### Unit

- `pkg/comdom`: строки/числа, JSON, `Capabilities`.
- `pkg/model/provider_catalog`: `/models`, ошибки, realtime reject.
- `pkg/model/create/deepseek.go`: payload, SSE-парсинг, tool calls, usage, JSON-режим.
- `pkg/model/deepseek`: `Request`, `RequestStreaming`, история, TTL/cleanup.
- `pkg/model/router`: `getModel`, `GetActiveUserManager`, `RequestStreaming`, каскад с DeepSeek.
- `pkg/comdb`: `DefaultProvidersModels` с `LEFT JOIN`, `SyncProviderModels` без realtime.

### Integration

- `httptest` mock DeepSeek:
  - обычный ответ;
  - streaming;
  - tool call → tool result → финальный ответ;
  - 401/429/500;
  - пустой ответ/битый SSE.

### Регресс

- `go test ./...`
- `go vet ./...`
- линтер из `.github/workflows/lint-and-fix.yml`

---

## 10. Риски и решения

| Риск | Решение |
|---|---|
| DeepSeek несовместим с Responses API | Отдельный Chat Completions клиент, не переиспользовать OpenAI `/responses` |
| Нет `json_schema` | `json_object` + схема в system prompt + валидация/retry |
| `deepseek-reasoner` может не поддерживать tools/JSON | Матрица возможностей по имени модели, fallback на `deepseek-chat` или явная ошибка |
| Нет embeddings | RAG отключить в MVP; позже fallback на OpenAI embeddings |
| Нет realtime; TTS только batch без русского | Явные ошибки для realtime + batch TTS через `/v1/tools/tts`; голос через ElevenLabs-каскад (TTS-звено может быть DeepSeek при `tts_backend=deepseek`) |
| STT только batch (нет streaming) | `TranscribeAudio` через `/v1/tools/asr`; realtime-транскрипция неподдерживается |
| `INNER JOIN realtime_models` ломает default-модель | Перейти на `LEFT JOIN` |
| Миграции на шардах/reference | Применить миграцию ко всем БД, обновить кэш reference-данных |
| Учёт токенов | Маппинг `prompt_tokens`/`completion_tokens`/`prompt_cache_hit_tokens` в существующую модель usage |
| Rate limits/таймауты | Использовать `comerrors`, retry только на 429/5xx с ограничением |

---

## 11. Порядок выполнения

1. `comdom` + миграция + `DefaultProvidersModels` (`LEFT JOIN`).
2. `provider_catalog` + `mode` константы.
3. `create.DeepSeekAgentClient` + `UniversalModel`.
4. Пакет `pkg/model/deepseek` (сначала `Request`, затем `RequestStreaming`, затем tools).
5. Роутер и `GetActiveUserManager`.
6. API/capabilities/документация.
7. Тесты, e2e с mock-сервером, проверка каскада.
8. Ручная проверка: ключ → синхронизация каталога → создание модели → текст → streaming → tools → голосовой каскад.

---

## 12. Критерии готовности

- DeepSeek виден в `AllProviders` и `GetProviderCapabilities()` как `llm`, `tts`, `stt`.
- Пользователь может сохранить API-ключ, синхронизировать `deepseek-chat` / `deepseek-reasoner`, создать модель и вести текстовый диалог.
- Работает streaming и tool/function calling.
- Работает batch-STT через `/v1/tools/asr` (WAV/Ogg Opus, до 120 с / 8 МБ).
- Работает batch-TTS через `/v1/tools/tts` (pcm/wav, голоса `stella`/`tide`, до 10 000 биллинговых символов).
- Голосовой каскад STT → DeepSeek → TTS работает при `realtime_backend=elevenlabs`; при `tts_backend=deepseek` TTS-звено каскада идёт через DeepSeek.
- Нативный realtime для DeepSeek возвращает понятную ошибку.
- Существующие провайдеры не деградировали, все тесты и линтер зелёные.
