// Package bridgelib provides a high-level bridge instance management API.
package bridgelib

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stieneee/gumble/gumble"
	"github.com/stieneee/gumble/gumbleutil"
	"github.com/stieneee/mumble-discord-bridge/internal/bridge"
	"github.com/stieneee/mumble-discord-bridge/internal/discord"
	"github.com/stieneee/mumble-discord-bridge/pkg/logger"
)

const (
	// Service names
	serviceDiscord = "discord"
	serviceMumble  = "mumble"

	// keyMode is the event data and status key that carries the bridge mode
	keyMode = "mode"

	// BridgeStatus.State values
	stateStopped  = "stopped"
	stateRunning  = "running"
	stateStarting = "starting"
)

// DiscordProvider is an interface for providing Discord functionality
type DiscordProvider interface {
	// GetClient returns the underlying discord.Client
	GetClient() discord.Client
	// SendMessage sends a message to a channel
	SendMessage(channelID, content string) error
}

// BridgeConfig holds the configuration for a bridge instance
type BridgeConfig struct {
	// The command prefix for the bot
	Command string

	// Mumble Configuration
	MumbleAddress     string
	MumblePort        int
	MumbleUsername    string
	MumblePassword    string
	MumbleInsecure    bool
	MumbleCertificate string
	MumbleChannel     string
	MumbleSendBuffer  int
	MumbleDisableText bool
	MumbleCommand     bool
	MumbleBotFlag     bool

	// Discord Configuration
	DiscordGID        string
	DiscordCID        string
	DiscordSendBuffer int
	DiscordTextMode   string
	DiscordCommand    bool

	// Bridge Configuration
	ChatBridge bool
	Mode       string
	Version    string

	// Event configuration
	EventBufferSize int

	// Sound notifications for Discord connect/disconnect events
	ConnectSoundURL    string
	DisconnectSoundURL string

	// Audio quality limits, in bits per second. 0 keeps the defaults
	// (Discord: Opus encoder default, ~51 kbps mono; Mumble: gumble default,
	// ~32 kbps). Applied when the audio pipeline starts.
	DiscordBitrate int
	MumbleBitrate  int

	// Logger for the bridge instance
	Logger logger.Logger
}

// BridgeInstance represents a single bridge instance
type BridgeInstance struct {
	// The internal bridge state
	State *bridge.BridgeState

	// The Discord provider
	discordProvider DiscordProvider

	// Bridge configuration
	config *BridgeConfig

	// Instance ID
	ID string

	// Logger for this bridge instance
	logger logger.Logger

	// Event handling
	eventDispatcher *EventDispatcher

	// Removal function for the Discord event handler
	removeEventHandler func()

	// The lock for protecting access to the bridge
	mu sync.Mutex

	// Flag to track if the bridge has been stopped
	stopped bool

	// Context for graceful shutdown
	ctx    context.Context
	cancel context.CancelFunc
}

// NewBridgeInstance creates a new bridge instance
func NewBridgeInstance(id string, config *BridgeConfig, discordProvider DiscordProvider) (*BridgeInstance, error) {
	return NewBridgeInstanceWithContext(context.Background(), id, config, discordProvider)
}

// NewBridgeInstanceWithContext creates a new bridge instance with context
func NewBridgeInstanceWithContext(ctx context.Context, id string, config *BridgeConfig, discordProvider DiscordProvider) (*BridgeInstance, error) {
	// Use provided logger or create a default console logger
	lgr := config.Logger
	if lgr == nil {
		lgr = logger.NewConsoleLogger()
	}

	// Create bridge-specific logger with the bridge ID
	bridgeLogger := lgr.WithBridgeID(id)

	bridgeLogger.Debug("BRIDGE_INIT", "Starting bridge instance creation")
	bridgeLogger.Debug("BRIDGE_INIT", fmt.Sprintf("Configuration: Mumble=%s:%d, Discord=%s:%s, Mode=%s",
		config.MumbleAddress, config.MumblePort, config.DiscordGID, config.DiscordCID, config.Mode))

	// Create context for this bridge instance
	bridgeCtx, cancel := context.WithCancel(ctx)

	// Create the bridge instance
	inst := &BridgeInstance{
		ID:              id,
		config:          config,
		discordProvider: discordProvider,
		logger:          bridgeLogger,
		ctx:             bridgeCtx,
		cancel:          cancel,
	}

	bridgeLogger.Debug("BRIDGE_INIT", "Bridge instance struct created successfully")

	// Initialize event dispatcher
	bufferSize := config.EventBufferSize
	if bufferSize <= 0 {
		bufferSize = 100 // Default buffer size
	}
	inst.eventDispatcher = NewEventDispatcher(id, bufferSize, bridgeLogger)
	inst.eventDispatcher.Start()
	bridgeLogger.Debug("BRIDGE_INIT", "Event dispatcher created and started")

	// Create the internal bridge state
	bridgeLogger.Debug("BRIDGE_INIT", "Creating internal bridge state")
	inst.State = &bridge.BridgeState{
		BridgeConfig: &bridge.BridgeConfig{
			Command:                    config.Command,
			MumbleAddr:                 config.MumbleAddress + ":" + strconv.Itoa(config.MumblePort),
			MumbleInsecure:             config.MumbleInsecure,
			MumbleCertificate:          config.MumbleCertificate,
			MumbleChannel:              splitChannel(config.MumbleChannel),
			MumbleStartStreamCount:     config.MumbleSendBuffer / 10,
			MumbleDisableText:          config.MumbleDisableText,
			MumbleCommand:              config.MumbleCommand,
			MumbleBotFlag:              config.MumbleBotFlag,
			GID:                        config.DiscordGID,
			CID:                        config.DiscordCID,
			DiscordStartStreamingCount: config.DiscordSendBuffer / 10,
			DiscordTextMode:            config.DiscordTextMode,
			DiscordBitrate:             config.DiscordBitrate,
			DiscordCommand:             config.DiscordCommand,
			ChatBridge:                 config.ChatBridge,
			Version:                    config.Version,
		},
		Connected:    false,
		DiscordUsers: make(map[string]bridge.DiscordUser),
		MumbleUsers:  make(map[string]bool),
		Logger:       bridgeLogger,
	}

	// Set back-reference to enable event forwarding
	inst.State.BridgeInstance = inst

	// Set DiscordChannelID now (before handlers are registered) to avoid race with GuildCreate
	inst.State.DiscordChannelID = config.DiscordCID

	// Setup Mumble config
	bridgeLogger.Debug("BRIDGE_INIT", "Setting up Mumble configuration")
	inst.State.BridgeConfig.MumbleConfig = gumble.NewConfig()
	inst.State.BridgeConfig.MumbleConfig.Username = config.MumbleUsername
	inst.State.BridgeConfig.MumbleConfig.Password = config.MumblePassword
	inst.State.BridgeConfig.MumbleConfig.AudioInterval = time.Millisecond * 10
	if config.MumbleBitrate > 0 {
		inst.State.BridgeConfig.MumbleConfig.AudioDataBytes = mumbleAudioDataBytes(config.MumbleBitrate, inst.State.BridgeConfig.MumbleConfig.AudioInterval)
		bridgeLogger.Info("BRIDGE_INIT", fmt.Sprintf("Mumble audio limited to %d bit/s (%d bytes per frame)",
			config.MumbleBitrate, inst.State.BridgeConfig.MumbleConfig.AudioDataBytes))
	}
	if config.MumbleBotFlag {
		inst.State.BridgeConfig.MumbleConfig.ClientType = 1 // BOT — tells Mumble server to exclude from user count
	}
	bridgeLogger.Debug("BRIDGE_INIT", fmt.Sprintf("Mumble config created for user: %s", config.MumbleUsername))

	// Create the Mumble listener
	bridgeLogger.Debug("BRIDGE_INIT", "Creating Mumble listener")
	inst.State.MumbleListener = &bridge.MumbleListener{
		Bridge: inst.State,
	}

	// Attach the Mumble listener
	bridgeLogger.Debug("BRIDGE_INIT", "Setting up Mumble event handlers")
	inst.setupMumbleListeners()
	bridgeLogger.Debug("BRIDGE_INIT", "Mumble listeners attached successfully")

	// Set the Discord client from provider
	bridgeLogger.Debug("BRIDGE_INIT", "Getting Discord client from provider")
	discordClient := inst.discordProvider.GetClient()
	inst.State.DiscordClient = discordClient
	bridgeLogger.Debug("BRIDGE_INIT", "Discord client obtained successfully")

	// Create Discord listener (implements discord.EventHandler)
	bridgeLogger.Debug("BRIDGE_INIT", "Creating Discord listener")
	inst.State.DiscordListener = &bridge.DiscordListener{
		Bridge: inst.State,
	}
	bridgeLogger.Debug("BRIDGE_INIT", "Discord listener created successfully")

	// Register event handler on the Discord client (supports multiple bridges
	// sharing one client; AddEventHandler returns a removal function).
	inst.removeEventHandler = discordClient.AddEventHandler(inst.State.DiscordListener)

	bridgeLogger.Info("BRIDGE_SETUP", "Discord event handler registered")

	// Set the bridge mode
	bridgeLogger.Debug("BRIDGE_INIT", fmt.Sprintf("Setting bridge mode to: %s", config.Mode))
	inst.setBridgeMode(config.Mode)
	bridgeLogger.Debug("BRIDGE_INIT", fmt.Sprintf("Bridge mode set to: %s", inst.State.Mode.String()))

	bridgeLogger.Info("BRIDGE_INIT", "Bridge instance created successfully")

	return inst, nil
}

// minMumbleAudioDataBytes keeps the Mumble Opus frame budget usable (~8 kbps at 10 ms).
const minMumbleAudioDataBytes = 10

// mumbleAudioDataBytes converts a target bitrate into gumble's per-frame Opus
// byte budget for the given frame interval.
func mumbleAudioDataBytes(bitrate int, interval time.Duration) int {
	n := int(int64(bitrate) * interval.Milliseconds() / 8000)
	if n < minMumbleAudioDataBytes {
		n = minMumbleAudioDataBytes
	}

	return n
}

// setupMumbleListeners sets up the Mumble event listeners
func (b *BridgeInstance) setupMumbleListeners() {
	// Create a listener with all the event handlers
	b.State.BridgeConfig.MumbleConfig.Attach(gumbleutil.Listener{
		Connect:     b.State.MumbleListener.MumbleConnect,
		UserChange:  b.State.MumbleListener.MumbleUserChange,
		TextMessage: b.State.MumbleListener.MumbleTextMessage,
	})
}

// Start starts the bridge instance
func (b *BridgeInstance) Start() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Reset the stopped flag if previously stopped
	b.logger.Debug("BRIDGE_START", fmt.Sprintf("Bridge stopped state: %v", b.stopped))
	if b.stopped {
		b.stopped = false
		b.logger.Info("BRIDGE_START", "Resetting stopped bridge for restart")
	}

	b.logger.Info("BRIDGE_START", fmt.Sprintf("Starting bridge (Discord GID: %s, CID: %s)", b.config.DiscordGID, b.config.DiscordCID))

	// Log important configuration values
	b.logger.Info("BRIDGE_CONFIG", fmt.Sprintf("ChatBridge=%v, MumbleDisableText=%v, DiscordTextMode=%s", b.config.ChatBridge, b.config.MumbleDisableText, b.config.DiscordTextMode))

	// Emit bridge starting event
	if b.eventDispatcher != nil {
		b.eventDispatcher.EmitEvent(EventBridgeStarting, map[string]interface{}{
			"discord_gid":    b.config.DiscordGID,
			"discord_cid":    b.config.DiscordCID,
			"mumble_address": b.config.MumbleAddress,
			"mumble_port":    b.config.MumblePort,
			keyMode:          b.config.Mode,
		}, nil)
	}

	// Validate essential configuration
	b.logger.Debug("BRIDGE_START", "Validating Discord client")
	if b.State.DiscordClient == nil {
		b.logger.Error("BRIDGE_START", "Discord client is nil - cannot start bridge")

		return errors.New("discord client is nil")
	}
	b.logger.Debug("BRIDGE_START", "Discord client validation passed")

	// Start the bridge based on its mode
	b.logger.Info("BRIDGE_MODE", fmt.Sprintf("Starting bridge in mode: %s", b.State.Mode))

	switch b.State.Mode {
	case bridge.BridgeModeAuto:
		b.logger.Info("BRIDGE_MODE", "Using Auto mode")
		// Populate existing Discord users (GuildCreate may have fired before handlers were registered)
		b.State.PopulateExistingDiscordUsers()
		b.State.AutoChanDie = make(chan bool)
		go b.State.MumblePingLoop(b.ctx)
		go b.State.AutoBridge()
	case bridge.BridgeModeConstant:
		b.logger.Info("BRIDGE_MODE", "Using Constant mode")
		b.logger.Debug("BRIDGE_MODE", "Starting constant mode goroutine")
		go func() {
			for {
				select {
				case <-b.ctx.Done():
					b.logger.Info("BRIDGE_STOP", "Context canceled, exiting constant mode loop")

					return
				default:
					b.logger.Info("BRIDGE_MODE", "Starting bridge in constant mode")

					// Set DiscordChannelID from config for constant mode
					b.State.DiscordChannelID = b.config.DiscordCID
					b.logger.Debug("BRIDGE_MODE", fmt.Sprintf("Set DiscordChannelID to %s", b.config.DiscordCID))

					b.logger.Debug("BRIDGE_START", "Stopping any existing Discord voice connection before reconnection")
					b.State.StopDiscordVoice()

					b.logger.Debug("BRIDGE_START", "Calling State.StartBridge()")

					// Start the bridge and verify it connected successfully
					b.State.StartBridge()
					b.logger.Debug("BRIDGE_START", "State.StartBridge() returned")

					// Check if the bridge is connected
					b.State.BridgeMutex.Lock()
					connected := b.State.Connected
					b.State.BridgeMutex.Unlock()

					if connected {
						b.logger.Info("BRIDGE_STATUS", "Bridge successfully connected in constant mode")
					} else {
						b.logger.Warn("BRIDGE_STATUS", "Bridge failed to connect in constant mode")
					}

					b.logger.Info("BRIDGE_STATUS", "Bridge exited, waiting 5 seconds before restarting")

					// Wait 5 seconds, but check for context cancellation
					select {
					case <-b.ctx.Done():
						b.logger.Info("BRIDGE_STOP", "Context canceled during wait, exiting constant mode loop")

						return
					case <-time.After(5 * time.Second):
						// Continue to next iteration
					}
				}
			}
		}()
	case bridge.BridgeModeMumble:
		b.logger.Info("BRIDGE_MODE", "Using Mumble presence mode")
		b.State.DiscordChannelID = b.config.DiscordCID
		b.State.AutoChanDie = make(chan bool)
		go b.State.MumblePresenceBridge()
	case bridge.BridgeModeManual:
		b.logger.Info("BRIDGE_MODE", "Using Manual mode")
		b.logger.Debug("BRIDGE_MODE", "Starting manual mode goroutine")
		go func() {
			b.logger.Info("BRIDGE_MODE", "Starting bridge in manual mode")

			// Set DiscordChannelID from config for manual mode
			b.State.DiscordChannelID = b.config.DiscordCID
			b.logger.Debug("BRIDGE_MODE", fmt.Sprintf("Set DiscordChannelID to %s", b.config.DiscordCID))

			b.logger.Debug("BRIDGE_START", "Calling State.StartBridge() in manual mode")
			b.State.StartBridge()
			b.logger.Debug("BRIDGE_START", "State.StartBridge() returned in manual mode")

			// Check if the bridge is connected
			b.State.BridgeMutex.Lock()
			connected := b.State.Connected
			b.State.BridgeMutex.Unlock()

			if connected {
				b.logger.Info("BRIDGE_STATUS", "Bridge successfully connected in manual mode")
			} else {
				b.logger.Warn("BRIDGE_STATUS", "Bridge failed to connect in manual mode")
			}

			b.logger.Info("BRIDGE_STATUS", "Bridge in manual mode exited")
		}()
	}

	// Emit bridge started event
	if b.eventDispatcher != nil {
		b.eventDispatcher.EmitEvent(EventBridgeStarted, map[string]interface{}{
			keyMode: b.config.Mode,
		}, nil)
	}

	return nil
}

// Stop stops the bridge instance
func (b *BridgeInstance) Stop() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.logger.Debug("BRIDGE_STOP", "Stop method called")

	// Check if already stopped
	if b.stopped {
		b.logger.Info("BRIDGE_STOP", "Bridge is already stopped")

		return nil
	}

	b.logger.Info("BRIDGE_STOP", "Stopping bridge")

	// Emit bridge stopping event
	if b.eventDispatcher != nil {
		b.eventDispatcher.EmitEventSync(EventBridgeStopping, map[string]interface{}{}, nil)
	}

	b.logger.Debug("BRIDGE_STOP", "Canceling context")

	// Cancel the context to signal all operations to stop
	b.cancel()

	// Mark bridge as stopped
	b.stopped = true
	b.logger.Debug("BRIDGE_STOP", "Bridge marked as stopped")

	// Stop the auto/mumble bridge if it's running
	if (b.State.Mode == bridge.BridgeModeAuto || b.State.Mode == bridge.BridgeModeMumble) && b.State.AutoChanDie != nil {
		b.logger.Debug("BRIDGE_STOP", "Sending stop signal to auto/mumble bridge")
		b.State.AutoChanDie <- true
		b.logger.Debug("BRIDGE_STOP", "Auto/mumble bridge stop signal sent")
	}

	// Stop the bridge if it's active.
	// Read state under lock, then unlock before blocking send/wait to avoid
	// deadlock if cleanup code needs BridgeMutex.
	b.logger.Debug("BRIDGE_STOP", "Checking bridge connection status")
	b.State.BridgeMutex.Lock()
	connected := b.State.Connected || b.State.BridgeActive
	b.State.BridgeMutex.Unlock()

	if connected {
		b.logger.Debug("BRIDGE_STOP", "Bridge is connected, sending die signal")
		select {
		case b.State.BridgeDie <- true:
		default:
		}
		b.logger.Debug("BRIDGE_STOP", "Waiting for bridge exit")
		b.State.WaitExit.Wait()
		b.logger.Debug("BRIDGE_STOP", "Bridge exit completed")
	} else {
		b.logger.Debug("BRIDGE_STOP", "Bridge is not connected, skipping die signal")
	}

	// Remove the Discord event handler so a stopped bridge no longer
	// receives events from the shared client.
	if b.removeEventHandler != nil {
		b.removeEventHandler()
		b.removeEventHandler = nil
	}

	// Emit bridge stopped event and stop event dispatcher
	if b.eventDispatcher != nil {
		b.eventDispatcher.EmitEventSync(EventBridgeStopped, map[string]interface{}{}, nil)
		b.eventDispatcher.Stop()
		b.logger.Debug("BRIDGE_STOP", "Event dispatcher stopped")
	}

	b.logger.Info("BRIDGE_STOP", "Bridge stopped successfully")

	return nil
}

// BridgeStatus represents comprehensive bridge status information
type BridgeStatus struct {
	ID               string                 `json:"id"`
	State            string                 `json:"state"`
	DiscordConnected bool                   `json:"discord_connected"`
	MumbleConnected  bool                   `json:"mumble_connected"`
	DiscordUsers     int                    `json:"discord_users"`
	MumbleUsers      int                    `json:"mumble_users"`
	Uptime           time.Duration          `json:"uptime"`
	Config           map[string]interface{} `json:"config"`
}

// GetStatus returns the basic status of the bridge (legacy method)
func (b *BridgeInstance) GetStatus() map[string]interface{} {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.State.BridgeMutex.Lock()
	defer b.State.BridgeMutex.Unlock()

	b.State.MumbleUsersMutex.Lock()
	defer b.State.MumbleUsersMutex.Unlock()

	b.State.DiscordUsersMutex.Lock()
	defer b.State.DiscordUsersMutex.Unlock()

	uptime := int64(0)

	// Read values while locks are already held (no second lock needed)
	connected := b.State.Connected
	startTime := b.State.StartTime

	if connected && !startTime.IsZero() {
		uptime = time.Since(startTime).Milliseconds()
	}

	return map[string]interface{}{
		"id":            b.ID,
		"connected":     connected,
		keyMode:         b.State.Mode.String(),
		"mumbleUsers":   len(b.State.MumbleUsers),
		"discordUsers":  len(b.State.DiscordUsers),
		"uptime":        uptime,
		"mumbleAddress": b.config.MumbleAddress,
		"mumblePort":    b.config.MumblePort,
		"discordGID":    b.config.DiscordGID,
		"discordCID":    b.config.DiscordCID,
		"stopped":       b.stopped,
	}
}

// ErrBridgeStopped is returned by SendChatMessage after Stop has been called.
var ErrBridgeStopped = errors.New("bridge is stopped")

// ErrBridgeNotConnected is returned by SendChatMessage while the bridge is not
// connected to both Discord and Mumble.
var ErrBridgeNotConnected = errors.New("bridge is not connected")

// SendChatMessage posts a notice from the bridge to both sides: the Discord
// voice channel's text chat (or DMs, per DiscordTextMode) and the bridge's
// Mumble channel (unless MumbleDisableText). It blocks for up to ~2s while the
// Mumble send completes. Callers should rate-limit repeated messages.
func (b *BridgeInstance) SendChatMessage(msg string) error {
	b.mu.Lock()
	stopped := b.stopped
	b.mu.Unlock()
	if stopped {
		return ErrBridgeStopped
	}

	b.State.BridgeMutex.Lock()
	connected := b.State.Connected
	b.State.BridgeMutex.Unlock()
	if !connected {
		return ErrBridgeNotConnected
	}

	b.State.SendAnnouncement(msg)

	return nil
}

// SetAudioPaused pauses (true) or resumes (false) audio forwarding in both
// directions while staying connected. User tracking, events and text chat
// keep working. The setting persists across reconnects until changed.
func (b *BridgeInstance) SetAudioPaused(paused bool) {
	b.State.SetAudioPaused(paused)
}

// IsAudioPaused reports whether audio forwarding is paused.
func (b *BridgeInstance) IsAudioPaused() bool {
	return b.State.IsAudioPaused()
}

// GetDetailedStatus returns comprehensive bridge status information
func (b *BridgeInstance) GetDetailedStatus() BridgeStatus {
	b.mu.Lock()
	defer b.mu.Unlock()

	status := BridgeStatus{
		ID:     b.ID,
		Config: make(map[string]interface{}),
	}

	// Get all state values with proper lock ordering: BridgeMutex -> MumbleUsersMutex -> DiscordUsersMutex
	if b.State != nil {
		b.State.BridgeMutex.Lock()
		b.State.MumbleUsersMutex.Lock()
		b.State.DiscordUsersMutex.Lock()

		// Read all protected values while holding all locks
		connected := b.State.Connected
		startTime := b.State.StartTime
		status.MumbleUsers = len(b.State.MumbleUsers)
		status.DiscordUsers = len(b.State.DiscordUsers)

		// Release locks in reverse order
		b.State.DiscordUsersMutex.Unlock()
		b.State.MumbleUsersMutex.Unlock()
		b.State.BridgeMutex.Unlock()

		// Determine state
		switch {
		case b.stopped:
			status.State = stateStopped
		case connected:
			status.State = stateRunning
		default:
			status.State = stateStarting
		}

		// Calculate uptime
		if connected && !startTime.IsZero() {
			status.Uptime = time.Since(startTime)
		}
	} else {
		if b.stopped {
			status.State = stateStopped
		} else {
			status.State = stateStarting
		}
	}

	// Add configuration information
	status.Config["mumble_address"] = b.config.MumbleAddress
	status.Config["mumble_port"] = b.config.MumblePort
	status.Config["discord_gid"] = b.config.DiscordGID
	status.Config["discord_cid"] = b.config.DiscordCID
	status.Config[keyMode] = b.config.Mode

	return status
}

// setBridgeMode sets the bridge mode based on a string
func (b *BridgeInstance) setBridgeMode(mode string) {
	switch mode {
	case "auto":
		b.State.Mode = bridge.BridgeModeAuto
	case "manual":
		b.State.Mode = bridge.BridgeModeManual
	case "mumble":
		b.State.Mode = bridge.BridgeModeMumble
	case "constant", "":
		// Default to constant mode if not specified
		b.State.Mode = bridge.BridgeModeConstant
	default:
		// For any unexpected value, use constant mode
		b.State.Mode = bridge.BridgeModeConstant
	}
}

// RegisterHandler registers a handler for a specific event type
func (b *BridgeInstance) RegisterHandler(eventType BridgeEventType, handler BridgeEventHandler) {
	if b.eventDispatcher != nil {
		b.eventDispatcher.RegisterHandler(eventType, handler)
	}
}

// EmitConnectionEvent emits a connection event (implements BridgeEventEmitter)
func (b *BridgeInstance) EmitConnectionEvent(service string, eventTypeInt int, connected bool, err error) {
	if b.eventDispatcher == nil {
		return
	}

	// Map service and event type to BridgeEventType
	var eventType BridgeEventType
	switch service {
	case serviceDiscord:
		switch eventTypeInt {
		case 0:
			eventType = EventDiscordConnecting
		case 1:
			eventType = EventDiscordConnected
		case 2:
			eventType = EventDiscordDisconnected
		case 3:
			eventType = EventDiscordReconnecting
		case 4:
			eventType = EventDiscordConnectionFailed
		default:
			return
		}
	case serviceMumble:
		switch eventTypeInt {
		case 0:
			eventType = EventMumbleConnecting
		case 1:
			eventType = EventMumbleConnected
		case 2:
			eventType = EventMumbleDisconnected
		case 3:
			eventType = EventMumbleReconnecting
		case 4:
			eventType = EventMumbleConnectionFailed
		default:
			return
		}
	default:
		return
	}

	// Emit event
	b.eventDispatcher.EmitEvent(eventType, map[string]interface{}{
		"service":   service,
		"connected": connected,
	}, err)
}

// EmitUserEvent emits a user join/leave event (implements BridgeInstance interface)
func (b *BridgeInstance) EmitUserEvent(service string, eventTypeInt int, username string, err error) {
	if b.eventDispatcher == nil {
		return
	}

	// Map service and event type to BridgeEventType
	var eventType BridgeEventType
	switch service {
	case serviceDiscord:
		switch eventTypeInt {
		case 0:
			eventType = EventUserJoinedDiscord
		case 1:
			eventType = EventUserLeftDiscord
		default:
			return
		}
	case serviceMumble:
		switch eventTypeInt {
		case 0:
			eventType = EventUserJoinedMumble
		case 1:
			eventType = EventUserLeftMumble
		default:
			return
		}
	default:
		return
	}

	// Emit event
	b.eventDispatcher.EmitEvent(eventType, map[string]interface{}{
		"service":  service,
		"username": username,
	}, err)
}

// EmitPresenceEvent publishes the current user rosters (implements the BridgeInstance
// interface used by the bridge state). Emitted once per connection from the presence
// announcement, after the Mumble server has delivered the channel user list.
func (b *BridgeInstance) EmitPresenceEvent(mumbleUsers, discordUsers []string) {
	if b.eventDispatcher == nil {
		return
	}
	b.eventDispatcher.EmitEvent(EventPresenceAnnounced, map[string]interface{}{
		"mumble_users":  mumbleUsers,
		"discord_users": discordUsers,
	}, nil)
}

// Helper function to split the channel string into a slice of strings
func splitChannel(channel string) []string {
	if channel == "" {
		return []string{}
	}

	// Strip leading and trailing quotes (both single and double)
	channel = strings.Trim(channel, "'\"")

	// Split the channel string by "/"
	// Example: "Root/Games/Minecraft" => ["Root", "Games", "Minecraft"]
	parts := strings.Split(channel, "/")

	// Trim whitespace from each part
	for i, part := range parts {
		parts[i] = strings.TrimSpace(part)
	}

	return parts
}
