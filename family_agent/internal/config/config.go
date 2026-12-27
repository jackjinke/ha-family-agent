// Package config loads the household's declarative configuration and Supervisor options.
package config

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
)

// Bundle contains the four configuration files, validated together before use.
type Bundle struct {
	Hub      HubConfig
	Nodes    NodesConfig
	Members  MembersConfig
	HAPolicy HAPolicyConfig
}

type HubConfig struct {
	Household     HouseholdConfig     `yaml:"household"`
	Storage       StorageConfig       `yaml:"storage"`
	LLM           LLMConfig           `yaml:"llm"`
	Speech        SpeechConfig        `yaml:"speech"`
	Memory        MemoryConfig        `yaml:"memory"`
	HomeAssistant HomeAssistantConfig `yaml:"homeassistant"`
	MCP           MCPConfig           `yaml:"mcp"`
	LANServer     LANServerConfig     `yaml:"lan_server"`
	Voiceprint    VoiceprintConfig    `yaml:"voiceprint"`
	WakeVerify    WakeVerifyConfig    `yaml:"wake_verify"`
	Endpoint      EndpointConfig      `yaml:"endpoint"`
	FollowUp      FollowUpConfig      `yaml:"follow_up"`
	Collector     CollectorConfig     `yaml:"collector"`
}

type EndpointConfig struct {
	Enabled       *bool `yaml:"enabled"`
	SoftSilenceMS int   `yaml:"soft_silence_ms"`
	HardSilenceMS int   `yaml:"hard_silence_ms"`
}

type FollowUpConfig struct {
	SoftWaitMS int `yaml:"soft_wait_ms"`
}

type CollectorConfig struct {
	Enabled bool   `yaml:"enabled"`
	Dir     string `yaml:"dir"`
}

type HouseholdConfig struct {
	Name               string `yaml:"name"`
	Timezone           string `yaml:"timezone"`
	Language           string `yaml:"language"`
	PromptTemplateFile string `yaml:"prompt_template_file"`
	StateTemplateFile  string `yaml:"state_template_file"`
}

type StorageConfig struct {
	SQLitePath          string `yaml:"sqlite_path"`
	PlaceholderCacheDir string `yaml:"placeholder_cache_dir"`
}
type LLMConfig struct {
	Adapter         string `yaml:"adapter"`
	BaseURL         string `yaml:"base_url"`
	APIKeyEnv       string `yaml:"api_key_env"`
	Model           string `yaml:"model"`
	ReasoningEffort string `yaml:"reasoning_effort"`
	Store           bool   `yaml:"store"`
	MaxToolRounds   int    `yaml:"max_tool_rounds"`
	TimeoutSeconds  int    `yaml:"timeout_seconds"`
}

type SpeechConfig struct {
	Adapter     string            `yaml:"adapter"`
	BaseURL     string            `yaml:"base_url"`
	APIKeyEnv   string            `yaml:"api_key_env"`
	STTModel    string            `yaml:"stt_model"`
	TTSModel    string            `yaml:"tts_model"`
	TTSVoice    string            `yaml:"tts_voice"`
	Placeholder PlaceholderConfig `yaml:"placeholder"`
}

type PlaceholderConfig struct {
	GraceMS         int               `yaml:"grace_ms"`
	ThinkingGraceMS int               `yaml:"thinking_grace_ms"`
	Phrases         map[string]string `yaml:"phrases"`
}

type MemoryConfig struct {
	TokenBudgets          TokenBudgetsConfig `yaml:"token_budgets"`
	SessionWindowMinutes  int                `yaml:"session_window_minutes"`
	SameNodeWindowSeconds int                `yaml:"same_node_window_seconds"`
	CurationQueueSize     int                `yaml:"curation_queue_size"`
}

type TokenBudgetsConfig struct {
	Room      int `yaml:"room"`
	Household int `yaml:"household"`
	Member    int `yaml:"member"`
	Session   int `yaml:"session"`
}

type HomeAssistantConfig struct {
	Mode     string `yaml:"mode"`
	URLEnv   string `yaml:"url_env"`
	TokenEnv string `yaml:"token_env"`
}

type MCPConfig struct {
	Servers []MCPServerConfig `yaml:"servers"`
}

type MCPServerConfig struct {
	Name           string `yaml:"name"`
	Transport      string `yaml:"transport"`
	URL            string `yaml:"url"`
	Optional       bool   `yaml:"optional"`
	BearerTokenEnv string `yaml:"bearer_token_env"`
	BearerToken    string `yaml:"-"`
}

type LANServerConfig struct {
	Enabled       bool              `yaml:"enabled"`
	ListenAddr    string            `yaml:"listen_addr"`
	CertFile      string            `yaml:"cert_file"`
	KeyFile       string            `yaml:"key_file"`
	ClientCAFile  string            `yaml:"client_ca_file"`
	RequireMTLS   bool              `yaml:"require_mtls"`
	NodeTokenEnv  string            `yaml:"node_token_env"`
	NodeTokens    map[string]string `yaml:"node_tokens"`
	NodeTokenEnvs map[string]string `yaml:"node_token_envs"`
}

type VoiceprintConfig struct {
	Enabled      bool     `yaml:"enabled"`
	Adapter      string   `yaml:"adapter"`
	ModelVersion string   `yaml:"model_version"`
	Command      string   `yaml:"command"`
	Args         []string `yaml:"args"`
	Threshold    float64  `yaml:"threshold"`
	Margin       float64  `yaml:"margin"`
	PairMode     string   `yaml:"pair_mode"`
}

type WakeVerifyConfig struct {
	Enabled                 bool     `yaml:"enabled"`
	ModelVersion            string   `yaml:"model_version"`
	AcceptedPatterns        []string `yaml:"accepted_patterns"`
	TimeoutMS               int      `yaml:"timeout_ms"`
	RequireWhenMediaPlaying bool     `yaml:"require_when_media_playing"`
}

type NodesConfig struct {
	AcousticGroups []AcousticGroupConfig `yaml:"acoustic_groups"`
	Nodes          []NodeConfig          `yaml:"nodes"`
}

type AcousticGroupConfig struct {
	GroupID          string `yaml:"group_id"`
	ElectionWindowMS int    `yaml:"election_window_ms"`
	CooldownMS       int    `yaml:"cooldown_ms"`
	LeaseTTLSeconds  int    `yaml:"lease_ttl_seconds"`
}

type NodeConfig struct {
	NodeID                       string              `yaml:"node_id"`
	HAMAC                        string              `yaml:"ha_mac"`
	HADeviceName                 string              `yaml:"ha_device_name"`
	CollectTurns                 bool                `yaml:"collect_turns"`
	VerifyWakeSpeaker            bool                `yaml:"verify_wake_speaker"`
	RoomID                       string              `yaml:"room_id"`
	HAAreaID                     string              `yaml:"ha_area_id"`
	AcousticGroupID              string              `yaml:"acoustic_group_id"`
	PrivacyLevel                 domain.PrivacyLevel `yaml:"privacy_level"`
	DefaultSpeechPace            string              `yaml:"default_speech_pace"`
	DefaultVADSilenceMS          int                 `yaml:"default_vad_silence_ms"`
	SoftFollowUpWaitMS           *int                `yaml:"soft_follow_up_wait_ms"`
	QuietHours                   QuietWindowConfig   `yaml:"quiet_hours"`
	OccupancyEntity              string              `yaml:"occupancy_entity"`
	AmbientMediaEntities         []string            `yaml:"ambient_media_entities"`
	AmbientMediaInactiveSwitches []string            `yaml:"ambient_media_inactive_switches"`
	Bootstrap                    *BootstrapConfig    `yaml:"bootstrap,omitempty"`
}

// BootstrapConfig configures optional hub-initiated SSH recovery for Linux satellites
// whose OS lacks an ungated boot-time autostart hook.
type BootstrapConfig struct {
	SSHHost             string `yaml:"ssh_host"`
	SSHPort             int    `yaml:"ssh_port"`
	SSHUser             string `yaml:"ssh_user"`
	SSHKeyFile          string `yaml:"ssh_key_file"`
	SSHHostKeySHA256    string `yaml:"ssh_host_key_sha256"`
	Command             string `yaml:"command"`
	OfflineGraceSeconds int    `yaml:"offline_grace_seconds"`
	MinRetrySeconds     int    `yaml:"min_retry_seconds"`
	MaxRetrySeconds     int    `yaml:"max_retry_seconds"`
}

type QuietWindowConfig struct {
	Start     string `yaml:"start"`
	End       string `yaml:"end"`
	VolumePct int    `yaml:"volume_pct"`
}

func softFollowUpValue(v *int) int {
	if v == nil {
		return -1
	}
	return *v
}

func (n NodeConfig) ToDomain() domain.NodeProfile {
	return domain.NodeProfile{
		NodeID:              n.NodeID,
		HAMAC:               strings.ToLower(strings.TrimSpace(n.HAMAC)),
		HADeviceName:        strings.TrimSpace(n.HADeviceName),
		VerifyWakeSpeaker:   n.VerifyWakeSpeaker,
		RoomID:              n.RoomID,
		HAAreaID:            n.HAAreaID,
		AcousticGroupID:     n.AcousticGroupID,
		PrivacyLevel:        n.PrivacyLevel,
		DefaultSpeechPace:   n.DefaultSpeechPace,
		DefaultVADSilenceMS: n.DefaultVADSilenceMS,
		SoftFollowUpWaitMS:  softFollowUpValue(n.SoftFollowUpWaitMS),
		QuietHours: domain.QuietWindow{
			Start: n.QuietHours.Start, End: n.QuietHours.End, VolumePct: n.QuietHours.VolumePct,
		},
		OccupancyEntity:              n.OccupancyEntity,
		AmbientMediaEntities:         slices.Clone(n.AmbientMediaEntities),
		AmbientMediaInactiveSwitches: slices.Clone(n.AmbientMediaInactiveSwitches),
	}
}

type MembersConfig struct {
	UnenrolledPolicy UnenrolledPolicyConfig            `yaml:"unenrolled_policy"`
	RoleDefaults     map[domain.Role]RoleDefaultConfig `yaml:"role_defaults"`
	Members          []MemberConfig                    `yaml:"members"`
}

type UnenrolledPolicyConfig struct {
	AllowWake           bool                 `yaml:"allow_wake"`
	AllowedMemoryScopes []domain.MemoryScope `yaml:"allowed_memory_scopes"`
	AllowPrivateMemory  bool                 `yaml:"allow_private_memory"`
	AllowMemoryWrites   bool                 `yaml:"allow_memory_writes"`
	SpeechPace          string               `yaml:"speech_pace"`
	VADSilenceMS        int                  `yaml:"vad_silence_ms"`
	MaxFollowUpTurns    int                  `yaml:"max_follow_up_turns"`
}

type RoleDefaultConfig struct {
	SpeechPace       string `yaml:"speech_pace"`
	VADSilenceMS     int    `yaml:"vad_silence_ms"`
	MaxFollowUpTurns int    `yaml:"max_follow_up_turns"`
}

type MemberConfig struct {
	MemberID              string      `yaml:"member_id"`
	DisplayName           string      `yaml:"display_name"`
	Role                  domain.Role `yaml:"role"`
	HAUserID              string      `yaml:"ha_user_id"`
	RoomPresenceEntity    string      `yaml:"room_presence_entity"`
	FallbackNotifyService string      `yaml:"fallback_notify_service"`
	MemoryProfile         *bool       `yaml:"memory_profile,omitempty"`
}

// HasMemoryProfile reports whether this member maintains a personal memory profile
// and durable memory write authority (defaults to true when omitted).
func (m MemberConfig) HasMemoryProfile() bool {
	return m.MemoryProfile == nil || *m.MemoryProfile
}

type HAPolicyConfig struct {
	Version                      int                                `yaml:"version"`
	DeniedDomains                []string                           `yaml:"denied_domains"`
	DeniedEntities               []string                           `yaml:"denied_entities"`
	ExposedDomains               []string                           `yaml:"exposed_domains"`
	ExposedEntities              []string                           `yaml:"exposed_entities"`
	RejectWildcards              bool                               `yaml:"reject_wildcards"`
	RejectRawAreaOrDeviceTargets bool                               `yaml:"reject_raw_area_or_device_targets"`
	DomainRules                  map[string]DomainRuleConfig        `yaml:"domain_rules"`
	EntityRules                  map[string]EntityRuleConfig        `yaml:"entity_rules"`
	ApprovedScripts              map[string]ApprovedScriptConfig    `yaml:"approved_scripts"`
	RoleOverrides                map[domain.Role]RoleOverrideConfig `yaml:"role_overrides"`
	ExtraCategories              map[string]ExtraCategoryConfig     `yaml:"extra_categories"`
	HAUIPolicy                   *HAUIPolicyConfig                  `yaml:"ha_ui_policy"`
}

// ExtraCategoryConfig declares a named on-demand read-only query bucket for
// ha_query_extra without adding per-turn prompt tokens.
type ExtraCategoryConfig struct {
	Description             string   `yaml:"description"`
	Domains                 []string `yaml:"domains"`
	DeviceClasses           []string `yaml:"device_classes"`
	Entities                []string `yaml:"entities"`
	EntityPatterns          []string `yaml:"entity_patterns"`
	ExcludePatterns         []string `yaml:"exclude_patterns"`
	ExcludeEntityCategories []string `yaml:"exclude_entity_categories"`
	ExcludeStates           []string `yaml:"exclude_states"`
	IncludeAttributes       []string `yaml:"include_attributes"`
}

// HAUIPolicyConfig configures expanded permissions for authenticated adult/senior
// Home Assistant UI sessions (NodeChannel == ha_ui) while preserving hard rails.
type HAUIPolicyConfig struct {
	BypassSatelliteRoomScope bool                `yaml:"bypass_satellite_room_scope"`
	AllowValidEntityControl  bool                `yaml:"allow_valid_entity_control"`
	DeniedWriteDomains       []string            `yaml:"denied_write_domains"`
	DeniedWritePatterns      []string            `yaml:"denied_write_patterns"`
	AllowedServicesByDomain  map[string][]string `yaml:"allowed_services_by_domain"`
}

type DomainRuleConfig struct {
	AllowedServices []string                     `yaml:"allowed_services"`
	AllowedEntities []string                     `yaml:"allowed_entities"`
	Scope           string                       `yaml:"scope"`
	AllowedRooms    []string                     `yaml:"allowed_rooms"`
	AllowedNodes    []string                     `yaml:"allowed_nodes"`
	RequiredParams  map[string]any               `yaml:"required_params"`
	ParamBounds     map[string]ParamBoundsConfig `yaml:"param_bounds"`
}

type EntityRuleConfig struct {
	AllowedServices []string                     `yaml:"allowed_services"`
	Scope           string                       `yaml:"scope"`
	AllowedRooms    []string                     `yaml:"allowed_rooms"`
	AllowedNodes    []string                     `yaml:"allowed_nodes"`
	RequiredParams  map[string]any               `yaml:"required_params"`
	ParamBounds     map[string]ParamBoundsConfig `yaml:"param_bounds"`
}

type ParamBoundsConfig struct {
	Min float64 `yaml:"min"`
	Max float64 `yaml:"max"`
}

type ApprovedScriptConfig struct {
	HAService      string         `yaml:"ha_service"`
	Description    string         `yaml:"description"`
	ReturnResponse bool           `yaml:"return_response,omitempty"`
	AllowedRoles   []domain.Role  `yaml:"allowed_roles"`
	AllowedRooms   []string       `yaml:"allowed_rooms"`
	AllowedNodes   []string       `yaml:"allowed_nodes"`
	Parameters     map[string]any `yaml:"parameters"`
}

// ParametersJSON preserves the configured schema for compilation by the guard.
func (s ApprovedScriptConfig) ParametersJSON() ([]byte, error) {
	return json.Marshal(s.Parameters)
}

type RoleOverrideConfig struct {
	Scope string `yaml:"scope"`
	// Omitted allowlists inherit unrestricted role defaults; empty allowlists deny all.
	AllowedRoomPrivacy          []domain.PrivacyLevel `yaml:"allowed_room_privacy"`
	AllowedServices             map[string][]string   `yaml:"allowed_services"`
	AllowHouseholdSchedules     bool                  `yaml:"allow_household_schedules"`
	AllowWholeHomeAnnouncements bool                  `yaml:"allow_whole_home_announcements"`
}

// SupervisorOptions holds overrides from the add-on's /data/options.json file.
type SupervisorOptions struct {
	ConfigDir     string `json:"config_dir"`
	LogLevel      string `json:"log_level"`
	APIToken      string `json:"api_token"`
	NodeToken     string `json:"node_token"`
	LLMApiKey     string `json:"llm_api_key"`
	SpeechApiKey  string `json:"speech_api_key"`
	HAUrl         string `json:"ha_url"`
	HAToken       string `json:"ha_token"`
	LANListenAddr string `json:"lan_listen_addr"`
}
