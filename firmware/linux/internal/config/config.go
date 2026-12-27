package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config holds the declarative runtime configuration for a Linux nodelink satellite.
type Config struct {
	Node     NodeConfig     `yaml:"node"`
	Hub      HubConfig      `yaml:"hub"`
	Wake     WakeConfig     `yaml:"wake"`
	Audio    AudioConfig    `yaml:"audio"`
	Playback PlaybackConfig `yaml:"playback"`
	LED      LEDConfig      `yaml:"led"`
}

type NodeConfig struct {
	NodeID          string `yaml:"node_id"`
	Board           string `yaml:"board"`
	FirmwareVersion string `yaml:"firmware_version"`
	Language        string `yaml:"language"`
	FullDuplex      *bool  `yaml:"full_duplex"`
}

func (n NodeConfig) IsFullDuplex() bool {
	return n.FullDuplex == nil || *n.FullDuplex
}

type HubConfig struct {
	URL               string `yaml:"url"`
	Token             string `yaml:"token"`
	TokenEnv          string `yaml:"token_env"`
	CACertFile        string `yaml:"ca_cert_file"`
	ClientCertFile    string `yaml:"client_cert_file"`
	ClientKeyFile     string `yaml:"client_key_file"`
	WakeUploadEnabled bool   `yaml:"wake_upload_enabled"`
	WakeUploadURL     string `yaml:"wake_upload_url"`
}

type WakeConfig struct {
	Phrase            string  `yaml:"phrase"`
	ModelPath         string  `yaml:"model_path"`
	TensorArenaBytes  int     `yaml:"tensor_arena_bytes"`
	ProbabilityCutoff float64 `yaml:"probability_cutoff"` // 0..1 probability or 1..255 quantized cutoff
	CandidateCutoff   int     `yaml:"candidate_cutoff"`   // 0..255 quantized cutoff; 0 disables candidate claims
	SlidingWindowSize int     `yaml:"sliding_window_size"`
	PersonalBankPath  string  `yaml:"personal_bank_path"`
	WakeProbe         *bool   `yaml:"wake_probe"`
	CandidateVerify   *bool   `yaml:"candidate_verify"`
}

func (w WakeConfig) IsWakeProbeEnabled() bool {
	return w.WakeProbe == nil || *w.WakeProbe
}

func (w WakeConfig) IsCandidateVerifyEnabled() bool {
	return w.CandidateVerify == nil || *w.CandidateVerify
}

// QuantizedCutoff converts either [0, 1] probability or [1, 255] uint8 cutoff to 1..255.
func (w WakeConfig) QuantizedCutoff() uint8 {
	v := w.ProbabilityCutoff
	if v <= 0 {
		return 250
	}
	if v <= 1.0 {
		q := int(v * 255.0)
		return uint8(max(1, min(255, q)))
	}
	return uint8(max(1, min(255, int(v))))
}

type AudioConfig struct {
	Backend            string  `yaml:"backend"` // "sonos_beam_gen2" | "alsa_mono" | "wav"
	ALSAConfigPath     string  `yaml:"alsa_config_path"`
	ALSALibraryPath    string  `yaml:"alsa_library_path"`
	MicDevice          string  `yaml:"mic_device"`
	MicRate            int     `yaml:"mic_rate"`
	MicChannels        int     `yaml:"mic_channels"`
	MicPeriodFrames    int     `yaml:"mic_period_frames"`
	MicBufferFrames    int     `yaml:"mic_buffer_frames"`
	RefDevice          string  `yaml:"ref_device"`
	RefRate            int     `yaml:"ref_rate"`
	RefChannels        int     `yaml:"ref_channels"`
	RefChannelMap      []int   `yaml:"ref_channel_map"`
	AFELibraryPath     string  `yaml:"afe_library_path"`
	AFEModelPath       string  `yaml:"afe_model_path"`
	AFEVoiceChannels   []int   `yaml:"afe_voice_channels"`
	AFESNRChannels     []int   `yaml:"afe_snr_channels"`
	AFEOutputScale     float64 `yaml:"afe_output_scale"`
	SNROffsetDB        float64 `yaml:"snr_offset_db"`
	MicctlDevice       string  `yaml:"micctl_device"`
	MicctlProcPath     string  `yaml:"micctl_proc_path"`
	AutoUnmuteOnStart  bool    `yaml:"auto_unmute_on_start"`
	WAVPath            string  `yaml:"wav_path"`
}

type PlaybackConfig struct {
	Backend           string            `yaml:"backend"` // "sonos_audioclip" | "noop"
	InfoURL           string            `yaml:"info_url"`
	APIBaseURL        string            `yaml:"api_base_url"`
	APIKey            string            `yaml:"api_key"`
	AppID             string            `yaml:"app_id"`
	PlayerID          string            `yaml:"player_id"` // optional; auto-discovered from info_url when empty
	StreamBindAddr    string            `yaml:"stream_bind_addr"`
	StreamPublicHost  string            `yaml:"stream_public_host"`
	CuePriority       string            `yaml:"cue_priority"`
	TTSPriority       string            `yaml:"tts_priority"`
	AnnouncePriority  string            `yaml:"announce_priority"`
	DuckDuringCapture bool              `yaml:"duck_during_capture"`
	TTSGain           float64           `yaml:"tts_gain"`
	CueGain           float64           `yaml:"cue_gain"`
	Cues              map[string]string `yaml:"cues"`
}

type LEDConfig struct {
	Backend     string `yaml:"backend"`      // "noop" | "sonos_ledmgr_readonly" | "sonos_ledmgr"
	LibraryPath string `yaml:"library_path"` // default "/lib/libsonos_dsmf_sonos-led-manager_c.so.1"
	IdleMode    string `yaml:"idle_mode"`    // "off" (default) | "stock"
}

// Load reads, applies defaults to, and validates a satellite YAML file.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read satellite config %q: %w", path, err)
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("parse satellite config %q: %w", path, err)
	}
	baseDir := filepath.Dir(path)
	cfg.applyDefaults(baseDir)
	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid satellite config %q: %w", path, err)
	}
	return cfg, nil
}

func resolvePath(baseDir, p string) string {
	p = strings.TrimSpace(p)
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Clean(filepath.Join(baseDir, p))
}

func (c *Config) applyDefaults(baseDir string) {
	c.Node.NodeID = strings.TrimSpace(c.Node.NodeID)
	c.Node.Board = cmp.Or(strings.TrimSpace(c.Node.Board), "linux-generic")
	c.Node.FirmwareVersion = cmp.Or(strings.TrimSpace(c.Node.FirmwareVersion), "0.1.0-linux.1")
	c.Node.Language = cmp.Or(strings.TrimSpace(c.Node.Language), "zh-CN")

	c.Hub.URL = strings.TrimSpace(c.Hub.URL)
	if c.Hub.Token == "" && strings.TrimSpace(c.Hub.TokenEnv) != "" {
		c.Hub.Token = strings.TrimSpace(os.Getenv(strings.TrimSpace(c.Hub.TokenEnv)))
	}
	c.Hub.CACertFile = resolvePath(baseDir, c.Hub.CACertFile)
	c.Hub.ClientCertFile = resolvePath(baseDir, c.Hub.ClientCertFile)
	c.Hub.ClientKeyFile = resolvePath(baseDir, c.Hub.ClientKeyFile)
	if c.Hub.WakeUploadEnabled && strings.TrimSpace(c.Hub.WakeUploadURL) == "" && c.Hub.URL != "" {
		if u, err := url.Parse(c.Hub.URL); err == nil {
			switch u.Scheme {
			case "wss":
				u.Scheme = "https"
			case "ws":
				u.Scheme = "http"
			}
			u.Path = "/upload/wake"
			u.RawQuery = ""
			c.Hub.WakeUploadURL = u.String()
		}
	}

	c.Wake.Phrase = cmp.Or(strings.TrimSpace(c.Wake.Phrase), "Hey Agent")
	c.Wake.ModelPath = resolvePath(baseDir, c.Wake.ModelPath)
	c.Wake.PersonalBankPath = resolvePath(baseDir, c.Wake.PersonalBankPath)
	if c.Wake.TensorArenaBytes <= 0 {
		c.Wake.TensorArenaBytes = 65536
	}
	if c.Wake.SlidingWindowSize <= 0 {
		c.Wake.SlidingWindowSize = 4
	}

	c.Audio.Backend = cmp.Or(strings.TrimSpace(c.Audio.Backend), "sonos_beam_gen2")
	c.Audio.ALSAConfigPath = cmp.Or(strings.TrimSpace(c.Audio.ALSAConfigPath), "/dev/shm/family_agent_asound.conf")
	c.Audio.ALSALibraryPath = cmp.Or(strings.TrimSpace(c.Audio.ALSALibraryPath), "/usr/lib/libasound.so.2")
	c.Audio.MicDevice = cmp.Or(strings.TrimSpace(c.Audio.MicDevice), "sonos_mic_rx")
	if c.Audio.MicRate <= 0 {
		if c.Audio.Backend == "sonos_beam_gen2" {
			c.Audio.MicRate = 48000
		} else {
			c.Audio.MicRate = 16000
		}
	}
	if c.Audio.MicChannels <= 0 {
		if c.Audio.Backend == "sonos_beam_gen2" {
			c.Audio.MicChannels = 4
		} else {
			c.Audio.MicChannels = 1
		}
	}
	if c.Audio.MicPeriodFrames <= 0 {
		if c.Audio.MicRate == 48000 {
			c.Audio.MicPeriodFrames = 768 // 16 ms exact match to 256-sample 16 kHz AFE frame
		} else {
			c.Audio.MicPeriodFrames = 256
		}
	}
	if c.Audio.MicBufferFrames <= 0 {
		c.Audio.MicBufferFrames = c.Audio.MicPeriodFrames * 4
	}
	c.Audio.RefDevice = cmp.Or(strings.TrimSpace(c.Audio.RefDevice), "family_agent_ref")
	if c.Audio.RefRate <= 0 {
		c.Audio.RefRate = 16000
	}
	if c.Audio.RefChannels <= 0 {
		c.Audio.RefChannels = 8
	}
	if len(c.Audio.RefChannelMap) == 0 {
		c.Audio.RefChannelMap = []int{0, 2, 3, 4, 5}
	}
	c.Audio.AFELibraryPath = cmp.Or(strings.TrimSpace(c.Audio.AFELibraryPath), "/lib/libsveafe.so")
	c.Audio.AFEModelPath = cmp.Or(strings.TrimSpace(c.Audio.AFEModelPath), "/opt/conf/afe-35-1.nnef.tgz")
	if len(c.Audio.AFEVoiceChannels) == 0 {
		c.Audio.AFEVoiceChannels = []int{0, 1, 2}
	}
	if len(c.Audio.AFESNRChannels) == 0 {
		c.Audio.AFESNRChannels = []int{3, 4}
	}
	if c.Audio.AFEOutputScale <= 0 {
		c.Audio.AFEOutputScale = 1.0
	}
	c.Audio.MicctlDevice = cmp.Or(strings.TrimSpace(c.Audio.MicctlDevice), "/dev/micctl")
	c.Audio.MicctlProcPath = cmp.Or(strings.TrimSpace(c.Audio.MicctlProcPath), "/proc/driver/micctl")
	c.Audio.WAVPath = resolvePath(baseDir, c.Audio.WAVPath)

	c.Playback.Backend = cmp.Or(strings.TrimSpace(c.Playback.Backend), "sonos_audioclip")
	c.Playback.InfoURL = cmp.Or(strings.TrimSpace(c.Playback.InfoURL), "http://127.0.0.1:1400/info")
	c.Playback.APIBaseURL = cmp.Or(strings.TrimSpace(c.Playback.APIBaseURL), "https://127.0.0.1:1443/api/v1")
	c.Playback.APIKey = cmp.Or(strings.TrimSpace(c.Playback.APIKey), "family-agent-satellite")
	c.Playback.AppID = cmp.Or(strings.TrimSpace(c.Playback.AppID), "org.ha_family_agent.satellite")
	c.Playback.StreamBindAddr = cmp.Or(strings.TrimSpace(c.Playback.StreamBindAddr), "127.0.0.1:0")
	c.Playback.StreamPublicHost = cmp.Or(strings.TrimSpace(c.Playback.StreamPublicHost), "127.0.0.1")
	c.Playback.CuePriority = cmp.Or(strings.ToUpper(strings.TrimSpace(c.Playback.CuePriority)), "HIGH")
	c.Playback.TTSPriority = cmp.Or(strings.ToUpper(strings.TrimSpace(c.Playback.TTSPriority)), "HIGH")
	c.Playback.AnnouncePriority = cmp.Or(strings.ToUpper(strings.TrimSpace(c.Playback.AnnouncePriority)), "HIGH")
	if c.Playback.TTSGain <= 0 {
		c.Playback.TTSGain = 1.0
	}
	if c.Playback.CueGain <= 0 {
		c.Playback.CueGain = 1.0
	}
	for k, v := range c.Playback.Cues {
		c.Playback.Cues[k] = resolvePath(baseDir, v)
	}

	c.LED.Backend = cmp.Or(strings.TrimSpace(c.LED.Backend), "noop")
	c.LED.LibraryPath = cmp.Or(strings.TrimSpace(c.LED.LibraryPath), "/lib/libsonos_dsmf_sonos-led-manager_c.so.1")
	c.LED.IdleMode = cmp.Or(strings.ToLower(strings.TrimSpace(c.LED.IdleMode)), "off")
}

func (c Config) Validate() error {
	if c.Node.NodeID == "" {
		return errors.New("node.node_id is required")
	}
	if c.Hub.URL == "" {
		return errors.New("hub.url is required")
	}
	u, err := url.Parse(c.Hub.URL)
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" {
		return fmt.Errorf("hub.url must be a valid ws:// or wss:// URL, got %q", c.Hub.URL)
	}
	if (c.Hub.ClientCertFile == "") != (c.Hub.ClientKeyFile == "") {
		return errors.New("hub.client_cert_file and hub.client_key_file must be set together")
	}
	if c.Wake.CandidateCutoff < 0 || c.Wake.CandidateCutoff > 255 {
		return fmt.Errorf("wake.candidate_cutoff must be 0..255, got %d", c.Wake.CandidateCutoff)
	}
	switch c.Audio.Backend {
	case "sonos_beam_gen2":
		if c.Audio.MicRate != 48000 && c.Audio.MicRate != 16000 {
			return fmt.Errorf("audio.mic_rate for sonos_beam_gen2 must be 48000 or 16000, got %d", c.Audio.MicRate)
		}
		if c.Audio.MicChannels != 4 {
			return fmt.Errorf("audio.mic_channels for sonos_beam_gen2 must be 4, got %d", c.Audio.MicChannels)
		}
		if len(c.Audio.RefChannelMap) != 5 {
			return fmt.Errorf("audio.ref_channel_map must list 5 driver channels, got %d", len(c.Audio.RefChannelMap))
		}
	case "alsa_mono", "wav":
	default:
		return fmt.Errorf("unsupported audio.backend %q", c.Audio.Backend)
	}
	switch c.Playback.Backend {
	case "sonos_audioclip":
		if strings.ContainsAny(c.Playback.APIKey, " \t\r\n") || c.Playback.APIKey == "" {
			return errors.New("playback.api_key must be non-empty without whitespace")
		}
	case "noop":
	default:
		return fmt.Errorf("unsupported playback.backend %q", c.Playback.Backend)
	}
	switch c.LED.Backend {
	case "noop", "sonos_ledmgr_readonly", "sonos_ledmgr":
	default:
		return fmt.Errorf("unsupported led.backend %q", c.LED.Backend)
	}
	switch c.LED.IdleMode {
	case "off", "stock":
	default:
		return fmt.Errorf("unsupported led.idle_mode %q (want off or stock)", c.LED.IdleMode)
	}
	return nil
}
