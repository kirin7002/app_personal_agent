package main

import (
	"context"
	"strings"
	"testing"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/realtime/qwen"
)

type ttsFallbackStub func(context.Context, string, func([]byte) error) error

func (f ttsFallbackStub) Synthesize(ctx context.Context, text string, emit func([]byte) error) error {
	return f(ctx, text, emit)
}

func TestQwenTTSUsesConciseSpeechAndPreservesCommandStates(t *testing.T) {
	longText := strings.Repeat("这里还有关于车辆状态的详细背景。", 20)
	cases := []struct {
		name, text, spoken, wantFallback string
		authoritative                    bool
	}{
		{
			name: "concise summary", text: longText,
			spoken: "左后窗关着，其他窗户的状态在屏幕上。",
		},
		{
			name: "concise summary with paragraph break", text: longText,
			spoken: "我是车载语音助手，能帮你控制空调、车窗，查天气和搜资料。\n\n想操作什么，直接说就行。",
		},
		{
			name: "natural two sentence summary", text: longText,
			spoken: "我这边只能控制空调和车窗，也能查天气、搜资料，没法设置闹钟或提醒，泡面这事得靠你自己的手机闹钟了。如果是车内的事，比如到点自动开空调，我可以帮你设定时车控。",
		},
		{
			name: "long summary retries with same-voice summary without reading detail", text: longText,
			spoken: longText, wantFallback: "详细结果放在屏幕上了。",
		},
		{
			name: "punctuation can vary", text: "车窗关好了。", spoken: "车窗关好了！",
			authoritative: true,
		},
		{
			name: "internal clause punctuation can vary", text: "正在处理，稍等一下。", spoken: "正在处理稍等一下。",
			authoritative: true,
		},
		{
			name: "reject a fabricated completion", text: "正在处理，稍等一下。",
			spoken: "已经关好了。", wantFallback: "正在处理，稍等一下。", authoritative: true,
		},
		{
			name: "reject changed target temperatures", text: "现在设的是22.5度。",
			spoken: "现在设的是225度。", wantFallback: "现在设的是22.5度。", authoritative: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.authoritative {
				ctx = contract.WithAuthoritativeSpeech(ctx)
			}
			var emitted []byte
			var retryText string
			tts := &qwenReadAloudTTS{
				speak: func(_ context.Context, _ string, hint string, pcm func([]byte) error) (string, error) {
					if tc.authoritative && !strings.Contains(hint, "业务播报原句") {
						t.Fatal("missing instruction to preserve authoritative wording")
					}
					if err := pcm([]byte{1, 2}); err != nil {
						return "", err
					}
					if len(emitted) != 0 {
						t.Fatal("audio was sent to the player before validation")
					}
					return tc.spoken, nil
				},
				readAloud: func(_ context.Context, text string, pcm func([]byte) error) (string, error) {
					retryText = text
					if err := pcm([]byte{5, 6}); err != nil {
						return "", err
					}
					return text, nil
				},
				fallback: ttsFallbackStub(func(_ context.Context, _ string, _ func([]byte) error) error {
					t.Fatal("unexpected fallback to a different TTS voice")
					return nil
				}),
			}
			err := tts.Synthesize(ctx, tc.text, func(pcm []byte) error {
				emitted = append(emitted, pcm...)
				return nil
			})
			wantPCM := []byte{1, 2}
			if tc.wantFallback != "" {
				wantPCM = []byte{5, 6}
			}
			if err != nil || retryText != tc.wantFallback || string(emitted) != string(wantPCM) {
				t.Fatalf("audio=%v retry=%q err=%v", emitted, retryText, err)
			}
		})
	}
}

func TestSelectDemoTTSPinsQwenVoiceWithoutLocalVoiceFallback(t *testing.T) {
	factory, err := qwen.New(qwen.Config{APIKey: "mock-key"})
	if err != nil {
		t.Fatalf("qwen.New: %v", err)
	}
	for _, mode := range []string{"", "auto", "qwen"} {
		synth, backend, err := selectDemoTTS(mode, factory)
		if err != nil || backend != "qwen" {
			t.Fatalf("mode=%q: backend=%q err=%v", mode, backend, err)
		}
		qtts, ok := synth.(*qwenReadAloudTTS)
		if !ok {
			t.Fatalf("mode=%q: expected *qwenReadAloudTTS, got %T", mode, synth)
		}
		if qtts.readAloud == nil {
			t.Fatalf("mode=%q: expected same-voice Qwen readAloud retry to be wired", mode)
		}
		if qtts.fallback != nil {
			t.Fatalf("mode=%q: expected no foreign-voice fallback when Qwen TTS is active, got %T", mode, qtts.fallback)
		}
	}
}
