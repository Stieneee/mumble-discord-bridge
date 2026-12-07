package bridge

import (
	"context"
	"math/rand"
	"testing"
	"time"

	"github.com/stieneee/gumble/gumble"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noiseChunk returns n samples of deterministic pseudo-random audio, which
// forces the Opus encoder to use its whole bitrate budget.
func noiseChunk(r *rand.Rand, n int) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(r.Intn(16000) - 8000)
	}

	return out
}

// runFromDiscordMixer feeds chunks into one Discord SSRC buffer, runs the
// Discord→Mumble mixer for d, and returns what it sent plus what is left in
// the input buffer.
func runFromDiscordMixer(t *testing.T, paused bool, chunks int, d time.Duration) (sent []gumble.AudioBuffer, remaining int) {
	t.Helper()

	b := createTestBridgeState(nil)
	b.BridgeConfig.MumbleStartStreamCount = 0
	b.SetAudioPaused(paused)
	dd := NewDiscordDuplex(b)

	r := rand.New(rand.NewSource(1)) //nolint:gosec // deterministic test audio, not security sensitive
	pcm := make(chan []int16, chunks)
	for range chunks {
		pcm <- noiseChunk(r, pcmChunkSize)
	}
	dd.fromDiscordMap[1] = fromDiscord{pcm: pcm, lastActivity: time.Now()}

	toMumble := make(chan gumble.AudioBuffer, 1000)
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()

	done := make(chan struct{})
	go func() {
		dd.fromDiscordMixer(ctx, toMumble)
		close(done)
	}()
	<-done

	close(toMumble)
	for buf := range toMumble {
		sent = append(sent, buf)
	}

	return sent, len(pcm)
}

func hasNonZero(buf []int16) bool {
	for _, v := range buf {
		if v != 0 {
			return true
		}
	}

	return false
}

func TestSetAudioPaused_Toggle(t *testing.T) {
	t.Parallel()

	b := createTestBridgeState(nil)
	assert.False(t, b.IsAudioPaused(), "new bridge must not start paused")

	b.SetAudioPaused(true)
	assert.True(t, b.IsAudioPaused())
	b.SetAudioPaused(true) // idempotent
	assert.True(t, b.IsAudioPaused())

	b.SetAudioPaused(false)
	assert.False(t, b.IsAudioPaused())
}

func TestFromDiscordMixer_UnpausedForwardsAudio(t *testing.T) {
	t.Parallel()

	sent, remaining := runFromDiscordMixer(t, false, 10, 250*time.Millisecond)

	audible := 0
	for _, buf := range sent {
		if hasNonZero(buf) {
			audible++
		}
	}
	assert.Equal(t, 10, audible, "every buffered chunk should be forwarded to Mumble")
	assert.Equal(t, 0, remaining)
}

func TestFromDiscordMixer_PausedDrainsWithoutForwarding(t *testing.T) {
	t.Parallel()

	sent, remaining := runFromDiscordMixer(t, true, 10, 250*time.Millisecond)

	for _, buf := range sent {
		assert.False(t, hasNonZero(buf), "no audible audio may reach Mumble while paused")
	}
	assert.Empty(t, sent, "nothing should be sent to Mumble while paused")
	assert.Equal(t, 0, remaining, "input must still be drained while paused so nothing stale plays on resume")
}

// runToDiscordOpusMixer feeds one 10ms chunk every 10ms into a Mumble stream
// (like a live speaker, so MixOneChunk's drift cap doesn't skip chunks), runs
// the Mumble→Discord mixer/encoder until the feed ends plus a margin, and
// returns the encoded frames plus what is left in the stream.
func runToDiscordOpusMixer(t *testing.T, paused bool, bitrate, chunks int) (frames [][]byte, remaining int) {
	t.Helper()

	b := createTestBridgeState(nil)
	b.BridgeConfig.DiscordBitrate = bitrate
	b.SetAudioPaused(paused)
	md := NewMumbleDuplex(b.Logger, b)
	b.MumbleStream = md
	dd := NewDiscordDuplex(b)

	stream := make(chan gumble.AudioBuffer, mumbleMaxBufferDepth*4)
	md.streams = append(md.streams, stream)

	opusBuffer := make(chan []byte, 1000)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		dd.toDiscordOpusMixer(ctx, opusBuffer)
		close(done)
	}()

	r := rand.New(rand.NewSource(2)) //nolint:gosec // deterministic test audio, not security sensitive
	ticker := time.NewTicker(10 * time.Millisecond)
	for range chunks {
		<-ticker.C
		stream <- noiseChunk(r, mumbleAudioChunkSize)
	}
	ticker.Stop()
	time.Sleep(100 * time.Millisecond) // let the mixer drain the tail
	cancel()
	<-done

	close(opusBuffer)
	for f := range opusBuffer {
		frames = append(frames, f)
	}

	return frames, len(stream)
}

func avgLen(frames [][]byte) float64 {
	total := 0
	for _, f := range frames {
		total += len(f)
	}

	return float64(total) / float64(len(frames))
}

func TestToDiscordOpusMixer_UnpausedEncodesAudio(t *testing.T) {
	t.Parallel()

	frames, remaining := runToDiscordOpusMixer(t, false, 0, 30)
	// Exact frame counts depend on scheduling (MixOneChunk drops backlog past
	// mumbleMaxBufferDepth if the mixer is starved), so only assert that live
	// audio is encoded at all; the paused test asserts the opposite.
	assert.NotEmpty(t, frames, "live Mumble audio should be encoded for Discord")
	assert.Equal(t, 0, remaining)
}

func TestToDiscordOpusMixer_PausedDrainsWithoutEncoding(t *testing.T) {
	t.Parallel()

	frames, remaining := runToDiscordOpusMixer(t, true, 0, 30)
	assert.Empty(t, frames, "no Opus frames may be produced for Discord while paused")
	assert.Equal(t, 0, remaining, "Mumble streams must still be drained while paused")
}

func TestToDiscordOpusMixer_BitrateLimitShrinksFrames(t *testing.T) {
	t.Parallel()

	defaultFrames, _ := runToDiscordOpusMixer(t, false, 0, 40)
	limitedFrames, _ := runToDiscordOpusMixer(t, false, 16000, 40)
	require.NotEmpty(t, defaultFrames)
	require.NotEmpty(t, limitedFrames)

	// 16 kbit/s at 20 ms frames is ~40 bytes per frame; the default for 48 kHz
	// mono noise is well above that.
	assert.Less(t, avgLen(limitedFrames), avgLen(defaultFrames)*0.75,
		"a 16 kbit/s DiscordBitrate should produce clearly smaller frames than the default")
	assert.LessOrEqual(t, avgLen(limitedFrames), 60.0)
}

func TestSendAnnouncement_SendsToDiscordChannel(t *testing.T) {
	t.Parallel()

	b := createTestBridgeState(nil)
	mock := &mockDiscordClient{}
	b.DiscordClient = mock
	b.BridgeConfig.DiscordTextMode = "channel"
	b.DiscordChannelID = "voice-channel-1"

	// No Mumble connection manager: the Mumble side must be skipped safely.
	b.SendAnnouncement("Free bridges support up to 5 people.")

	msgs := mock.getSentMessages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "voice-channel-1", msgs[0].channelID)
	assert.Equal(t, "Free bridges support up to 5 people.", msgs[0].content)
}

func TestSendAnnouncement_RespectsDisabledTextModes(t *testing.T) {
	t.Parallel()

	b := createTestBridgeState(nil)
	mock := &mockDiscordClient{}
	b.DiscordClient = mock
	b.BridgeConfig.DiscordTextMode = "disabled"
	b.BridgeConfig.MumbleDisableText = true
	b.DiscordChannelID = "voice-channel-1"

	b.SendAnnouncement("hello")

	assert.Empty(t, mock.getSentMessages())
}

func TestSendDisconnectAnnouncement_UsesSharedPath(t *testing.T) {
	t.Parallel()

	b := createTestBridgeState(nil)
	mock := &mockDiscordClient{}
	b.DiscordClient = mock
	b.BridgeConfig.DiscordTextMode = "channel"
	b.DiscordChannelID = "voice-channel-1"

	b.sendDisconnectAnnouncement()

	msgs := mock.getSentMessages()
	require.Len(t, msgs, 1)
	assert.Equal(t, "Bridge disconnected.", msgs[0].content)
}
