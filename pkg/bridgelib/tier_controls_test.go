package bridgelib

import (
	"errors"
	"testing"
	"time"

	"github.com/stieneee/mumble-discord-bridge/internal/discord"
)

type testDiscordProvider struct{ client discord.Client }

func (p *testDiscordProvider) GetClient() discord.Client { return p.client }

func (p *testDiscordProvider) SendMessage(_, _ string) error { return nil }

func newTestInstance(t *testing.T, cfg *BridgeConfig) *BridgeInstance {
	t.Helper()
	if cfg.Logger == nil {
		cfg.Logger = &MockTestLogger{}
	}
	if cfg.Mode == "" {
		cfg.Mode = "auto"
	}
	inst, err := NewBridgeInstance("test-bridge", cfg, &testDiscordProvider{client: &mockBridgeLibClient{ready: true}})
	if err != nil {
		t.Fatalf("NewBridgeInstance: %v", err)
	}
	t.Cleanup(inst.eventDispatcher.Stop)

	return inst
}

func TestMumbleAudioDataBytes(t *testing.T) {
	tests := []struct {
		bitrate int
		want    int
	}{
		{24000, 30}, // free tier
		{32000, 40}, // gumble default
		{64000, 80},
		{1000, minMumbleAudioDataBytes}, // clamped
	}
	for _, tt := range tests {
		if got := mumbleAudioDataBytes(tt.bitrate, 10*time.Millisecond); got != tt.want {
			t.Errorf("mumbleAudioDataBytes(%d, 10ms) = %d, want %d", tt.bitrate, got, tt.want)
		}
	}
}

func TestNewBridgeInstance_AppliesBitrates(t *testing.T) {
	inst := newTestInstance(t, &BridgeConfig{DiscordBitrate: 24000, MumbleBitrate: 24000})

	if got := inst.State.BridgeConfig.DiscordBitrate; got != 24000 {
		t.Errorf("DiscordBitrate = %d, want 24000", got)
	}
	if got := inst.State.BridgeConfig.MumbleConfig.AudioDataBytes; got != 30 {
		t.Errorf("Mumble AudioDataBytes = %d, want 30", got)
	}
}

func TestNewBridgeInstance_DefaultBitratesUnchanged(t *testing.T) {
	inst := newTestInstance(t, &BridgeConfig{})

	if got := inst.State.BridgeConfig.DiscordBitrate; got != 0 {
		t.Errorf("DiscordBitrate = %d, want 0 (encoder default)", got)
	}
	if got := inst.State.BridgeConfig.MumbleConfig.AudioDataBytes; got != 40 {
		t.Errorf("Mumble AudioDataBytes = %d, want gumble default 40", got)
	}
}

func TestSendChatMessage_Errors(t *testing.T) {
	inst := newTestInstance(t, &BridgeConfig{DiscordTextMode: "disabled", MumbleDisableText: true})

	if err := inst.SendChatMessage("hi"); !errors.Is(err, ErrBridgeNotConnected) {
		t.Fatalf("not connected: err = %v, want ErrBridgeNotConnected", err)
	}

	inst.State.BridgeMutex.Lock()
	inst.State.Connected = true
	inst.State.BridgeMutex.Unlock()
	if err := inst.SendChatMessage("hi"); err != nil {
		t.Fatalf("connected: err = %v, want nil", err)
	}

	inst.mu.Lock()
	inst.stopped = true
	inst.mu.Unlock()
	if err := inst.SendChatMessage("hi"); !errors.Is(err, ErrBridgeStopped) {
		t.Fatalf("stopped: err = %v, want ErrBridgeStopped", err)
	}
}

func TestSetAudioPaused_Instance(t *testing.T) {
	inst := newTestInstance(t, &BridgeConfig{})

	if inst.IsAudioPaused() {
		t.Fatal("new instance must not be paused")
	}
	inst.SetAudioPaused(true)
	if !inst.IsAudioPaused() || !inst.State.IsAudioPaused() {
		t.Fatal("SetAudioPaused(true) not reflected")
	}
	inst.SetAudioPaused(false)
	if inst.IsAudioPaused() {
		t.Fatal("SetAudioPaused(false) not reflected")
	}
}
