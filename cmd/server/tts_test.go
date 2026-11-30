package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/realtime/qwen"
)

type ttsFallbackStub func(context.Context, string, func([]byte) error) error

func (f ttsFallbackStub) Synthesize(ctx context.Context, text string, emit func([]byte) error) error {
	return f(ctx, text, emit)
}

func TestQwenTTSStreamsNonAuthoritativeRepliesImmediately(t *testing.T) {
	longText := strings.Repeat("这里还有关于车辆状态的详细背景。", 20)
	var emitted []byte
	streamedDuringSpeak := false
	tts := &qwenReadAloudTTS{
		speak: func(_ context.Context, _ string, _ string, pcm func([]byte) error) (string, error) {
			if err := pcm([]byte{1, 2}); err != nil {
				return "", err
			}
			streamedDuringSpeak = len(emitted) == 2
			if err := pcm([]byte{3, 4}); err != nil {
				return "", err
			}
			return "左后窗关着，其他窗户的状态在屏幕上。", nil
		},
		readAloud: func(_ context.Context, _ string, _ func([]byte) error) (string, error) {
			t.Fatal("readAloud should not be called when streaming succeeds")
			return "", nil
		},
	}
	if err := tts.Synthesize(context.Background(), longText, func(pcm []byte) error {
		emitted = append(emitted, pcm...)
		return nil
	}); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if !streamedDuringSpeak {
		t.Fatal("expected non-authoritative PCM chunks to stream immediately before response.done")
	}
	if string(emitted) != string([]byte{1, 2, 3, 4}) {
		t.Fatalf("unexpected audio: %v", emitted)
	}
}

func TestQwenTTSRetriesBeforeFirstAudioOnStreamFailure(t *testing.T) {
	longText := strings.Repeat("这里还有关于车辆状态的详细背景。", 20)
	var emitted []byte
	var retryText string
	tts := &qwenReadAloudTTS{
		speak: func(_ context.Context, _ string, _ string, _ func([]byte) error) (string, error) {
			return "", errors.New("upstream reset before audio")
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
	if err := tts.Synthesize(context.Background(), longText, func(pcm []byte) error {
		emitted = append(emitted, pcm...)
		return nil
	}); err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if retryText != "详细结果放在屏幕上了。" || string(emitted) != string([]byte{5, 6}) {
		t.Fatalf("retry=%q audio=%v", retryText, emitted)
	}
}

func TestQwenTTSAuthoritativeUsesDirectVerbatimReadAloudAndValidatesBeforePlayback(t *testing.T) {
	cases := []struct {
		name, text, firstSpoken string
		wantAttempts            int
	}{
		{
			name: "punctuation can vary", text: "车窗关好了。", firstSpoken: "车窗关好了！",
			wantAttempts: 1,
		},
		{
			name: "internal clause punctuation can vary", text: "正在处理，稍等一下。", firstSpoken: "正在处理稍等一下。",
			wantAttempts: 1,
		},
		{
			name: "reject fabricated completion and retry verbatim", text: "正在处理，稍等一下。",
			firstSpoken: "已经关好了。", wantAttempts: 2,
		},
		{
			name: "reject changed target temperatures and retry verbatim", text: "现在设的是22.5度。",
			firstSpoken: "现在设的是225度。", wantAttempts: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := contract.WithAuthoritativeSpeech(context.Background())
			var emitted []byte
			attempts := 0
			tts := &qwenReadAloudTTS{
				speak: func(_ context.Context, _ string, _ string, _ func([]byte) error) (string, error) {
					t.Fatal("authoritative speech should go directly to readAloud without calling SpeakWithStyle")
					return "", nil
				},
				readAloud: func(_ context.Context, text string, pcm func([]byte) error) (string, error) {
					attempts++
					if attempts == 1 {
						if err := pcm([]byte{1, 2}); err != nil {
							return "", err
						}
						if len(emitted) != 0 {
							t.Fatal("authoritative audio was sent to the player before validation")
						}
						return tc.firstSpoken, nil
					}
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
			if tc.wantAttempts == 2 {
				wantPCM = []byte{5, 6}
			}
			if err != nil || attempts != tc.wantAttempts || string(emitted) != string(wantPCM) {
				t.Fatalf("attempts=%d audio=%v err=%v", attempts, emitted, err)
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
