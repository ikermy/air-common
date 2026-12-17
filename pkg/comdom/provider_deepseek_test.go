package comdom

import "testing"

func TestProviderDeepSeekRoundTrip(t *testing.T) {
	if got := ProviderDeepSeek.String(); got != "deepseek" {
		t.Fatalf("String()=%q, want deepseek", got)
	}
	p, err := FromString("deepseek")
	if err != nil {
		t.Fatalf("FromString(deepseek) error: %v", err)
	}
	if p != ProviderDeepSeek {
		t.Fatalf("FromString(deepseek)=%d, want %d", p, ProviderDeepSeek)
	}
	if !p.IsValid() {
		t.Fatalf("ProviderDeepSeek must be valid")
	}
	if p != 5 {
		t.Fatalf("ProviderDeepSeek=%d, want 5 (model_providers.Id)", p)
	}
	if !p.IsLLM() || p.IsVoiceOnly() {
		t.Fatalf("DeepSeek must be LLM and not voice-only")
	}
}

func TestProviderDeepSeekCapabilities(t *testing.T) {
	if !ProviderDeepSeek.Supports(CapabilityLLM) {
		t.Fatalf("DeepSeek must support LLM")
	}
	if !ProviderDeepSeek.Supports(CapabilitySTT) {
		t.Fatalf("DeepSeek must support batch STT")
	}
	if !ProviderDeepSeek.Supports(CapabilityTTS) {
		t.Fatalf("DeepSeek must support batch TTS")
	}
	for _, c := range []Capability{
		CapabilityRealtime,
		CapabilityVoiceClone,
		CapabilityMusic,
		CapabilitySpeechToSpeech,
	} {
		if ProviderDeepSeek.Supports(c) {
			t.Fatalf("DeepSeek must not support %s", c)
		}
	}
}
