package main

import (
	"context"
	"strings"
	"testing"

	"github.com/kirin7002/app_personal_agent/contract"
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
			name: "long summary falls back without reading detail", text: longText,
			spoken: longText, wantFallback: "详细结果放在屏幕上了。",
		},
		{
			name: "punctuation can vary", text: "车窗关好了。", spoken: "车窗关好了！",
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
			var fallbackText string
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
				fallback: ttsFallbackStub(func(_ context.Context, text string, pcm func([]byte) error) error {
					fallbackText = text
					return pcm([]byte{3, 4})
				}),
			}
			err := tts.Synthesize(ctx, tc.text, func(pcm []byte) error {
				emitted = append(emitted, pcm...)
				return nil
			})
			wantPCM := []byte{1, 2}
			if tc.wantFallback != "" {
				wantPCM = []byte{3, 4}
			}
			if err != nil || fallbackText != tc.wantFallback || string(emitted) != string(wantPCM) {
				t.Fatalf("audio=%v fallback=%q err=%v", emitted, fallbackText, err)
			}
		})
	}
}
