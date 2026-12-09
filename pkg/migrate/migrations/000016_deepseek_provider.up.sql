-- DeepSeek provider: LLM with batch STT (no realtime/TTS/embeddings).
-- Provider.Id must match comdom.ProviderDeepSeek (5).
INSERT INTO `model_providers` (`Id`, `Name`, `Code`, `IsActive`)
VALUES (5, 'deepseek', 'deepseek', 1)
ON DUPLICATE KEY UPDATE `Name` = VALUES(`Name`), `Code` = VALUES(`Code`), `IsActive` = VALUES(`IsActive`);

INSERT INTO `gpt_models` (`Provider`, `IsDefault`, `Name`)
SELECT 5, 1, 'deepseek-chat' FROM DUAL
WHERE NOT EXISTS (
    SELECT 1 FROM `gpt_models` WHERE `Provider` = 5 AND `Name` = 'deepseek-chat'
);

INSERT INTO `gpt_models` (`Provider`, `IsDefault`, `Name`)
SELECT 5, 0, 'deepseek-reasoner' FROM DUAL
WHERE NOT EXISTS (
    SELECT 1 FROM `gpt_models` WHERE `Provider` = 5 AND `Name` = 'deepseek-reasoner'
);
