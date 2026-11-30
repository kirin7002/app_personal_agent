package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/realtime/qwen"
)

func selectLocalFallbackTTS() (contract.SpeechSynthesizer, string) {
	if runtime.GOOS == "darwin" {
		if _, err := exec.LookPath("say"); err == nil {
			return macSayTTS{voice: "Tingting"}, "say"
		}
	}
	return toneTTS{}, "tone"
}

func selectDemoTTS(mode string, qwenFactory *qwen.Factory) (contract.SpeechSynthesizer, string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "auto":
		if qwenFactory != nil {
			// Keep voice timbre strictly pinned to Qwen; never silently fall back to macOS Tingting.
			return newQwenReadAloudTTS(qwenFactory, nil), "qwen", nil
		}
		fallback, fallbackName := selectLocalFallbackTTS()
		return fallback, fallbackName, nil
	case "say":
		if _, err := exec.LookPath("say"); err != nil {
			return nil, "", errors.New("TTS_MODE=say requires the macOS 'say' command")
		}
		return macSayTTS{voice: "Tingting"}, "say", nil
	case "qwen":
		if qwenFactory == nil {
			return nil, "", errors.New("TTS_MODE=qwen requires DASHSCOPE_API_KEY")
		}
		return newQwenReadAloudTTS(qwenFactory, nil), "qwen", nil
	case "tone":
		return toneTTS{}, "tone", nil
	default:
		return nil, "", fmt.Errorf("unsupported TTS_MODE %q (use auto, say, qwen, or tone)", mode)
	}
}

type macSayTTS struct {
	voice string
}

func (t macSayTTS) Synthesize(ctx context.Context, text string, emit func([]byte) error) error {
	dir, err := os.MkdirTemp("", "vehicle-demo-tts-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "speech.wav")
	voice := t.voice
	if voice == "" {
		voice = "Tingting"
	}
	cmd := exec.CommandContext(ctx, "say", "-v", voice, "--data-format=LEI16@24000", "-o", path, "-f", "-")
	cmd.Stdin = strings.NewReader(text)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("macOS say TTS failed: %w", err)
	}
	wav, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	pcm, err := extractMono24kPCM(wav)
	if err != nil {
		return err
	}
	return emitPCMChunks(pcm, 4800, emit)
}

type recentSpeechEntry struct {
	key string
	at  time.Time
}

type qwenReadAloudTTS struct {
	speak     func(context.Context, string, string, func([]byte) error) (string, error)
	readAloud func(context.Context, string, func([]byte) error) (string, error)
	fallback  contract.SpeechSynthesizer
	logger    *slog.Logger
	now       func() time.Time

	mu     sync.Mutex
	recent []recentSpeechEntry
}

func newQwenReadAloudTTS(factory *qwen.Factory, fallback contract.SpeechSynthesizer) *qwenReadAloudTTS {
	return &qwenReadAloudTTS{
		speak:     factory.SpeakWithStyle,
		readAloud: factory.ProbeReadAloud,
		fallback:  fallback,
		now:       time.Now,
	}
}

func normalizeSpeechKey(text string) string {
	r := strings.NewReplacer(" ", "", "\n", "", "\t", "", "。", "", "，", "", "？", "", "！", "", "?", "", "!", "", "：", "", ":", "")
	return strings.TrimSpace(r.Replace(text))
}

var pushyToneKeywords = []string{
	"快点", "赶紧", "快一点", "怎么这么慢", "好慢", "磨蹭", "墨迹",
	"听不懂", "听不清吗", "耳朵", "烦死", "真烦", "啰嗦", "废话",
	"到底行不行", "行不行啊", "搞什么", "干嘛呢", "干什么吃的", "笨", "傻", "有病", "气死", "急死了",
}

func isPushyOrHarshTone(userText string) bool {
	trimmed := strings.TrimSpace(userText)
	if trimmed == "" {
		return false
	}
	for _, kw := range pushyToneKeywords {
		if strings.Contains(trimmed, kw) {
			return true
		}
	}
	return false
}

func (t *qwenReadAloudTTS) nextStyleHint(ctx context.Context, text string) string {
	clock := time.Now
	if t.now != nil {
		clock = t.now
	}
	now := clock().UTC()
	cutoff := now.Add(-2 * time.Minute)
	key := normalizeSpeechKey(text)
	userText := contract.UserUtteranceFromContext(ctx)
	pushyTone := isPushyOrHarshTone(userText)

	t.mu.Lock()
	kept := t.recent[:0]
	repeatCount := 0
	for _, entry := range t.recent {
		if entry.at.Before(cutoff) {
			continue
		}
		kept = append(kept, entry)
		if key != "" && entry.key == key {
			repeatCount++
		}
	}
	kept = append(kept, recentSpeechEntry{key: key, at: now})
	if len(kept) > 16 {
		kept = kept[len(kept)-16:]
	}
	t.recent = kept
	t.mu.Unlock()

	switch {
	case pushyTone:
		return "【当前语境】用户有点着急。语气温和、利落，开口先说现在办到了哪一步。"
	case repeatCount > 0:
		return "【当前语境】用户刚听过类似说明。语气像接着上句话说，直接讲还需要的那一点。"
	default:
		return "【当前语境】正常交流。像在车里说话，语气放松，直接说重点。"
	}
}

func shortSpokenText(text string) bool {
	const maxSpokenRunes = 140
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.ContainsAny(trimmed, "{}|") || strings.Contains(trimmed, "```") {
		return false
	}
	runes := 0
	for _, r := range trimmed {
		if !unicode.IsSpace(r) {
			runes++
		}
	}
	return runes > 0 && runes <= maxSpokenRunes
}

func spokenLineKey(text string) string {
	// Ignore whitespace and clause/quote punctuation while keeping decimal points, conditions, and numbers intact.
	const ignoredPunct = "，,、；;：:。！？!?「」『』“”‘’\"'"
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || strings.ContainsRune(ignoredPunct, r) {
			return -1
		}
		return r
	}, text)
}

func collectQwenAudio(fn func(func([]byte) error) (string, error)) ([]byte, string, error) {
	const maxAudioBytes = 24000 * 2 * 20
	var audio []byte
	spoken, err := fn(func(pcm []byte) error {
		if len(audio)+len(pcm) > maxAudioBytes {
			return errors.New("Qwen voice response is too long")
		}
		audio = append(audio, pcm...)
		return nil
	})
	if err == nil && (len(audio) == 0 || strings.TrimSpace(spoken) == "") {
		err = errors.New("Qwen voice response is missing audio or transcript")
	}
	return audio, spoken, err
}

func validateQwenSpoken(expected, spoken string, authoritative bool) error {
	if authoritative && spokenLineKey(spoken) != spokenLineKey(expected) {
		return errors.New("Qwen changed the authoritative speech")
	}
	if !authoritative && !shortSpokenText(spoken) {
		return errors.New("Qwen voice summary is too long or structured")
	}
	return nil
}

func (t *qwenReadAloudTTS) Synthesize(ctx context.Context, text string, emit func([]byte) error) error {
	authoritative := contract.IsAuthoritativeSpeech(ctx)

	// Non-authoritative replies (capability overview, weather, search, general chat) stream
	// PCM chunks directly as they arrive from Qwen so time-to-first-audio stays ~1s instead of
	// waiting for the full utterance to finish synthesizing.
	if !authoritative {
		hint := t.nextStyleHint(ctx, text)
		const maxAudioBytes = 24000 * 2 * 20
		var emittedBytes int
		spoken, err := t.speak(ctx, text, hint, func(pcm []byte) error {
			if emittedBytes+len(pcm) > maxAudioBytes {
				return errors.New("Qwen voice response is too long")
			}
			if err := emit(pcm); err != nil {
				return err
			}
			emittedBytes += len(pcm)
			return nil
		})
		if err == nil && emittedBytes > 0 {
			return nil
		}
		if emittedBytes > 0 {
			// Audio has already been streamed to the player; never splice a second utterance.
			if t.logger != nil && ctx.Err() == nil {
				t.logger.Warn("qwen tts stream ended early", "error", err, "emitted_bytes", emittedBytes, "spoken_runes", utf8.RuneCountInString(spoken))
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			err = errors.New("Qwen voice response is missing audio")
		}
		if t.logger != nil {
			t.logger.Warn("qwen tts stream failed before first audio", "error", err)
		}
		retryText := text
		if !shortSpokenText(text) {
			retryText = "详细结果放在屏幕上了。"
		}
		if t.readAloud != nil {
			retryAudio, retrySpoken, retryErr := collectQwenAudio(func(cb func([]byte) error) (string, error) {
				return t.readAloud(ctx, retryText, cb)
			})
			if retryErr == nil && shortSpokenText(retrySpoken) {
				return emitPCMChunks(retryAudio, 4800, emit)
			}
			if retryErr != nil {
				err = retryErr
			}
		}
		if t.fallback != nil {
			return t.fallback.Synthesize(ctx, retryText, emit)
		}
		return err
	}

	// Authoritative vehicle state announcements go directly to strict verbatim ProbeReadAloud
	// (avoiding a wasted SpeakWithStyle round-trip that paraphrases command states) and verify
	// the transcript before playing so fabricated completions or wrong numbers can never speak.
	attempt := func() ([]byte, string, error) {
		if t.readAloud != nil {
			return collectQwenAudio(func(cb func([]byte) error) (string, error) {
				return t.readAloud(ctx, text, cb)
			})
		}
		hint := t.nextStyleHint(ctx, text) + "\n【业务播报原句】逐字说出原句，语气自然，不增删或改写词句。"
		return collectQwenAudio(func(cb func([]byte) error) (string, error) {
			return t.speak(ctx, text, hint, cb)
		})
	}

	var lastErr error
	maxAttempts := 1
	if t.readAloud != nil {
		maxAttempts = 2
	}
	for i := range maxAttempts {
		audio, spoken, err := attempt()
		if err == nil {
			err = validateQwenSpoken(text, spoken, true)
		}
		if err == nil {
			return emitPCMChunks(audio, 4800, emit)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr = err
		if t.logger != nil {
			t.logger.Warn("qwen tts authoritative attempt rejected",
				"attempt", i+1,
				"error", err,
				"spoken_runes", utf8.RuneCountInString(spoken),
			)
		}
	}
	if t.fallback != nil {
		return t.fallback.Synthesize(ctx, text, emit)
	}
	return lastErr
}

// toneTTS is a cross-platform fallback emitting a soft 0.35s 440 Hz 24 kHz mono
// PCM16LE tone so voice playback remains protocol-valid without external TTS tools.
type toneTTS struct{}

func (toneTTS) Synthesize(_ context.Context, _ string, emit func([]byte) error) error {
	const (
		sampleRate = 24000
		samples    = 8400 // 0.35s
		freq       = 440.0
		amplitude  = 3000.0
	)
	pcm := make([]byte, samples*2)
	for i := range samples {
		v := int16(amplitude * math.Sin(2*math.Pi*freq*float64(i)/sampleRate))
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(v))
	}
	return emitPCMChunks(pcm, 4800, emit)
}

func emitPCMChunks(pcm []byte, chunkSize int, emit func([]byte) error) error {
	for len(pcm) > 0 {
		n := min(len(pcm), chunkSize)
		if err := emit(pcm[:n]); err != nil {
			return err
		}
		pcm = pcm[n:]
	}
	return nil
}

func extractMono24kPCM(wav []byte) ([]byte, error) {
	if len(wav) < 12 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, errors.New("invalid WAVE container")
	}
	var pcm []byte
	valid := false
	for part := wav[12:]; len(part) >= 8; {
		length := int(binary.LittleEndian.Uint32(part[4:8]))
		if length > len(part)-8 {
			return nil, io.ErrUnexpectedEOF
		}
		data := part[8 : 8+length]
		switch string(part[:4]) {
		case "fmt ":
			valid = len(data) >= 16 &&
				binary.LittleEndian.Uint16(data[:2]) == 1 &&
				binary.LittleEndian.Uint16(data[2:4]) == 1 &&
				binary.LittleEndian.Uint32(data[4:8]) == 24000 &&
				binary.LittleEndian.Uint16(data[14:16]) == 16
		case "data":
			pcm = data
		}
		step := 8 + length + length%2
		if step > len(part) {
			break
		}
		part = part[step:]
	}
	if !valid || len(pcm) == 0 || len(pcm)%2 != 0 {
		return nil, errors.New("speech WAVE must contain 24 kHz mono PCM16LE")
	}
	return pcm, nil
}
