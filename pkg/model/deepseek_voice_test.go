package model

import (
	"testing"

	"github.com/ikermy/air-common/v2/pkg/comdom"
	"github.com/ikermy/air-common/v2/pkg/model/create"
	"github.com/ikermy/air-common/v2/pkg/model/elevenlabs"
)

func TestDeepSeekTTSRequestFromElevenLabs(t *testing.T) {
	got, err := deepSeekTTSRequestFromElevenLabs(elevenlabs.SynthesizeRequest{
		Text:    "hello",
		VoiceID: "TIDE",
		Format:  "pcm_24000",
	}, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Text != "hello" || got.Voice != create.DeepSeekTTSVoiceTide || got.Format != create.DeepSeekTTSFormatPCM {
		t.Fatalf("unexpected mapping: %+v", got)
	}

	got, err = deepSeekTTSRequestFromElevenLabs(elevenlabs.SynthesizeRequest{Text: "hello", Format: "wav"}, false)
	if err != nil {
		t.Fatalf("wav mapping error: %v", err)
	}
	if got.Voice != create.DeepSeekTTSVoiceStella || got.Format != create.DeepSeekTTSFormatWAV {
		t.Fatalf("wav defaults mapping: %+v", got)
	}

	if _, err := deepSeekTTSRequestFromElevenLabs(elevenlabs.SynthesizeRequest{Text: "hello", Format: "wav"}, true); err == nil {
		t.Fatal("wav streaming must be rejected")
	}
	if _, err := deepSeekTTSRequestFromElevenLabs(elevenlabs.SynthesizeRequest{Text: "hello", Format: "opus_48000_32"}, false); err == nil {
		t.Fatal("opus over HTTP must be rejected")
	}
	if _, err := deepSeekTTSRequestFromElevenLabs(elevenlabs.SynthesizeRequest{Text: "hello", VoiceID: "voice-1"}, false); err == nil {
		t.Fatal("unknown voice must be rejected")
	}
}

func TestDeepSeekVoices(t *testing.T) {
	r := &Router{}
	list, err := r.ListVoices(1, comdom.ProviderDeepSeek, 0, 0, "")
	if err != nil {
		t.Fatalf("ListVoices error: %v", err)
	}
	if len(list.Items) != 2 || list.Total != 2 {
		t.Fatalf("unexpected voices: %+v", list)
	}

	voice, err := r.GetVoice(1, comdom.ProviderDeepSeek, create.DeepSeekTTSVoiceStella)
	if err != nil {
		t.Fatalf("GetVoice error: %v", err)
	}
	if voice.ID != create.DeepSeekTTSVoiceStella {
		t.Fatalf("voice id=%q", voice.ID)
	}
	if _, err := r.GetVoice(1, comdom.ProviderDeepSeek, "unknown"); err == nil {
		t.Fatal("unknown DeepSeek voice must fail")
	}
}

func TestNormalizeDeepSeekTTSVoice(t *testing.T) {
	cases := map[string]string{
		"":        create.DeepSeekTTSVoiceStella,
		"stella":  create.DeepSeekTTSVoiceStella,
		"TIDE":    create.DeepSeekTTSVoiceTide,
		"voice-1": create.DeepSeekTTSVoiceStella,
	}
	for input, want := range cases {
		if got := normalizeDeepSeekTTSVoice(input); got != want {
			t.Fatalf("normalizeDeepSeekTTSVoice(%q)=%q, want %q", input, got, want)
		}
	}
}

func TestDefaultCascadeTTSFactoryDeepSeek(t *testing.T) {
	tts := defaultCascadeTTSFactory(comdom.ProviderDeepSeek, 1, "key")
	if _, ok := tts.(*deepSeekCascadeTTS); !ok {
		t.Fatalf("factory returned %T, want *deepSeekCascadeTTS", tts)
	}
}
