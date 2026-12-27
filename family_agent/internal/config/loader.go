package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // Keep IANA zones available in the add-on without a system zoneinfo database.

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"gopkg.in/yaml.v3"
)

// LoadBundle loads the four household YAML files in configDir.
func LoadBundle(configDir string) (*Bundle, error) {
	return LoadFromFiles(
		filepath.Join(configDir, "hub.yaml"),
		filepath.Join(configDir, "nodes.yaml"),
		filepath.Join(configDir, "members.yaml"),
		filepath.Join(configDir, "ha-policy.yaml"),
	)
}

// LoadFromFiles returns no bundle unless every file decodes and validates successfully.
func LoadFromFiles(hubPath, nodesPath, membersPath, policyPath string) (*Bundle, error) {
	bundle := &Bundle{
		Hub: HubConfig{
			Household: HouseholdConfig{Timezone: "UTC"},
			Storage: StorageConfig{
				SQLitePath: "/data/family_agent.db", PlaceholderCacheDir: "/data/placeholders",
			},
			LLM:    LLMConfig{Adapter: "responses", MaxToolRounds: 4, TimeoutSeconds: 25},
			Speech: SpeechConfig{Adapter: "mimo", Placeholder: PlaceholderConfig{GraceMS: 400}},
			Memory: MemoryConfig{
				TokenBudgets:         TokenBudgetsConfig{Room: 600, Household: 800, Member: 600, Session: 1200},
				SessionWindowMinutes: 10,
				CurationQueueSize:    64,
			},
			HomeAssistant: HomeAssistantConfig{Mode: "supervisor"},
			LANServer:     LANServerConfig{ListenAddr: ":8443", NodeTokenEnv: "FAMILY_AGENT_NODE_TOKEN"},
			Voiceprint:    VoiceprintConfig{Adapter: "spectral", Threshold: 0.80, Margin: 0.08},
		},
		Members: MembersConfig{
			UnenrolledPolicy: UnenrolledPolicyConfig{
				AllowWake:           true,
				AllowedMemoryScopes: []domain.MemoryScope{domain.ScopeRoom, domain.ScopeHousehold, domain.ScopeSession},
				SpeechPace:          "normal", VADSilenceMS: 950, MaxFollowUpTurns: 4,
			},
		},
		HAPolicy: HAPolicyConfig{Version: 1, RejectWildcards: true, RejectRawAreaOrDeviceTargets: true},
	}
	if err := decodeYAML(hubPath, &bundle.Hub); err != nil {
		return nil, err
	}
	if bundle.Hub.Speech.STTModel == "" {
		bundle.Hub.Speech.STTModel = "mimo-v2.5-asr"
	}
	if bundle.Hub.Speech.TTSModel == "" {
		bundle.Hub.Speech.TTSModel = "mimo-v2.5-tts"
	}
	hubDir := filepath.Dir(hubPath)
	if p := strings.TrimSpace(bundle.Hub.Household.PromptTemplateFile); p != "" && !filepath.IsAbs(p) {
		bundle.Hub.Household.PromptTemplateFile = filepath.Join(hubDir, p)
	}
	if p := strings.TrimSpace(bundle.Hub.Household.StateTemplateFile); p != "" && !filepath.IsAbs(p) {
		bundle.Hub.Household.StateTemplateFile = filepath.Join(hubDir, p)
	}
	if err := bundle.Hub.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", hubPath, err)
	}

	var nodes nodesYAML
	if err := decodeYAML(nodesPath, &nodes); err != nil {
		return nil, err
	}
	var err error
	bundle.Nodes, err = nodes.toConfig()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", nodesPath, err)
	}

	for _, n := range bundle.Nodes.Nodes {
		if n.VerifyWakeSpeaker && (!bundle.Hub.Voiceprint.Enabled || !bundle.Hub.LANServer.Enabled || !bundle.Hub.LANServer.RequireMTLS) {
			return nil, fmt.Errorf("node %q: verify_wake_speaker requires voiceprint and an mTLS LAN server", n.NodeID)
		}
	}

	if err := decodeYAML(membersPath, &bundle.Members); err != nil {
		return nil, err
	}
	if err := bundle.Members.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", membersPath, err)
	}

	if err := decodeYAML(policyPath, &bundle.HAPolicy); err != nil {
		return nil, err
	}
	if err := bundle.HAPolicy.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", policyPath, err)
	}
	for _, denied := range [...]string{"lock", "cover", "camera", "alarm_control_panel", "hassio", "update"} {
		if !slices.Contains(bundle.HAPolicy.DeniedDomains, denied) {
			bundle.HAPolicy.DeniedDomains = append(bundle.HAPolicy.DeniedDomains, denied)
		}
	}
	return bundle, nil
}

func decodeYAML[T any](path string, dst *T) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)
	if err := decoder.Decode(&dst); err != nil {
		return fmt.Errorf("%s: decode YAML: %w", path, err)
	}
	if dst == nil {
		return fmt.Errorf("%s: expected a YAML configuration mapping, got null", path)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return fmt.Errorf("%s: decode YAML: %w", path, err)
		}
		return fmt.Errorf("%s: expected exactly one YAML document", path)
	}
	return nil
}

// LoadSupervisorOptions treats an absent options file as having no overrides.
func LoadSupervisorOptions(path string) (*SupervisorOptions, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return &SupervisorOptions{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var options *SupervisorOptions
	if err := decoder.Decode(&options); err != nil {
		return nil, fmt.Errorf("%s: decode Supervisor options: %w", path, err)
	}
	if options == nil {
		return nil, fmt.Errorf("%s: expected a Supervisor options object, got null", path)
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, fmt.Errorf("%s: decode Supervisor options: %w", path, err)
		}
		return nil, fmt.Errorf("%s: expected exactly one Supervisor options object", path)
	}
	return options, nil
}

// ResolveEnvSecret prefers a nonempty environment value over the fallback.
func ResolveEnvSecret(envName, fallback string) string {
	if value := os.Getenv(envName); value != "" {
		return value
	}
	return fallback
}

func (c HubConfig) validate() error {
	zone := c.Household.Timezone
	if zone == "" || zone == "Local" {
		return fmt.Errorf("household.timezone %q must be an IANA timezone", zone)
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return fmt.Errorf("household.timezone %q must be an IANA timezone: %w", zone, err)
	}
	if c.Voiceprint.Enabled {
		switch c.Voiceprint.Adapter {
		case "spectral":
		case "onnx_cmd":
			if !filepath.IsAbs(c.Voiceprint.Command) || strings.TrimSpace(c.Voiceprint.ModelVersion) == "" {
				return errors.New("voiceprint.onnx_cmd requires an absolute command path and a model_version")
			}
		default:
			return errors.New("voiceprint.adapter must be spectral or onnx_cmd")
		}
		if c.Voiceprint.Threshold == 0 {
			return errors.New("enabled voiceprint requires a positive threshold")
		}
	}
	if math.IsNaN(c.Voiceprint.Threshold) || c.Voiceprint.Threshold < 0 || c.Voiceprint.Threshold > 1 {
		return fmt.Errorf("voiceprint.threshold must be between 0 and 1, got %v", c.Voiceprint.Threshold)
	}
	if math.IsNaN(c.Voiceprint.Margin) || c.Voiceprint.Margin < 0 || c.Voiceprint.Margin >= 1 {
		return fmt.Errorf("voiceprint.margin must be in [0, 1), got %v", c.Voiceprint.Margin)
	}
	if mode := strings.TrimSpace(c.Voiceprint.PairMode); mode != "" && mode != "strict" && mode != "trust_enrolled" {
		return fmt.Errorf("voiceprint.pair_mode must be strict or trust_enrolled, got %q", c.Voiceprint.PairMode)
	}
	if c.LANServer.Enabled && (strings.TrimSpace(c.LANServer.CertFile) == "" || strings.TrimSpace(c.LANServer.KeyFile) == "") {
		return errors.New("lan_server.enabled requires both cert_file and key_file")
	}
	if c.Collector.Enabled {
		dir := strings.TrimSpace(c.Collector.Dir)
		if dir == "" || !filepath.IsAbs(dir) || strings.ContainsRune(dir, '\x00') {
			return errors.New("collector.enabled requires an absolute collector.dir path")
		}
	}

	if c.WakeVerify.Enabled && len(c.WakeVerify.AcceptedPatterns) == 0 {
		return errors.New("wake_verify.enabled requires at least one pattern in wake_verify.accepted_patterns")
	}
	for i, pattern := range c.WakeVerify.AcceptedPatterns {
		if strings.TrimSpace(pattern) == "" {
			return fmt.Errorf("wake_verify.accepted_patterns[%d] must not be empty", i)
		}
		if _, err := regexp.Compile(pattern); err != nil {
			return fmt.Errorf("wake_verify.accepted_patterns[%d]: %w", i, err)
		}
	}
	if c.FollowUp.SoftWaitMS != 0 && (c.FollowUp.SoftWaitMS < 1500 || c.FollowUp.SoftWaitMS > 15000) {
		return fmt.Errorf("follow_up.soft_wait_ms must be 0 or between 1500 and 15000, got %d", c.FollowUp.SoftWaitMS)
	}
	return nonNegative(
		numericField{"wake_verify.timeout_ms", c.WakeVerify.TimeoutMS},
		numericField{"endpoint.soft_silence_ms", c.Endpoint.SoftSilenceMS},
		numericField{"endpoint.hard_silence_ms", c.Endpoint.HardSilenceMS},
		numericField{"llm.max_tool_rounds", c.LLM.MaxToolRounds},
		numericField{"llm.timeout_seconds", c.LLM.TimeoutSeconds},
		numericField{"speech.placeholder.grace_ms", c.Speech.Placeholder.GraceMS},
		numericField{"speech.placeholder.thinking_grace_ms", c.Speech.Placeholder.ThinkingGraceMS},
		numericField{"memory.session_window_minutes", c.Memory.SessionWindowMinutes},
		numericField{"memory.same_node_window_seconds", c.Memory.SameNodeWindowSeconds},
		numericField{"memory.curation_queue_size", c.Memory.CurationQueueSize},
		numericField{"memory.token_budgets.room", c.Memory.TokenBudgets.Room},
		numericField{"memory.token_budgets.household", c.Memory.TokenBudgets.Household},
		numericField{"memory.token_budgets.member", c.Memory.TokenBudgets.Member},
		numericField{"memory.token_budgets.session", c.Memory.TokenBudgets.Session},
	)
}

// Pointer fields distinguish omitted group timings from explicitly configured zeroes.
type acousticGroupYAML struct {
	GroupID          string `yaml:"group_id"`
	ElectionWindowMS *int   `yaml:"election_window_ms"`
	CooldownMS       *int   `yaml:"cooldown_ms"`
	LeaseTTLSeconds  *int   `yaml:"lease_ttl_seconds"`
}

type nodesYAML struct {
	AcousticGroups []acousticGroupYAML `yaml:"acoustic_groups"`
	Nodes          []NodeConfig        `yaml:"nodes"`
}

func (c nodesYAML) toConfig() (NodesConfig, error) {
	out := NodesConfig{Nodes: c.Nodes}
	if c.AcousticGroups != nil {
		out.AcousticGroups = make([]AcousticGroupConfig, len(c.AcousticGroups))
	}
	groups := make(map[string]struct{}, len(c.AcousticGroups))
	for i, raw := range c.AcousticGroups {
		group := AcousticGroupConfig{
			GroupID:          raw.GroupID,
			ElectionWindowMS: valueOr(raw.ElectionWindowMS, 150),
			CooldownMS:       valueOr(raw.CooldownMS, 500),
			LeaseTTLSeconds:  valueOr(raw.LeaseTTLSeconds, 30),
		}
		if err := addID(groups, "group_id", group.GroupID); err != nil {
			return NodesConfig{}, fmt.Errorf("acoustic_groups[%d]: %w", i, err)
		}
		if group.ElectionWindowMS < 50 || group.ElectionWindowMS > 300 {
			return NodesConfig{}, fmt.Errorf("acoustic group %q: election_window_ms must be between 50 and 300, got %d", group.GroupID, group.ElectionWindowMS)
		}
		if err := nonNegative(numericField{"cooldown_ms", group.CooldownMS}, numericField{"lease_ttl_seconds", group.LeaseTTLSeconds}); err != nil {
			return NodesConfig{}, fmt.Errorf("acoustic group %q: %w", group.GroupID, err)
		}
		out.AcousticGroups[i] = group
	}

	nodes := make(map[string]struct{}, len(out.Nodes))
	for i := range out.Nodes {
		node := &out.Nodes[i]
		if err := addID(nodes, "node_id", node.NodeID); err != nil {
			return NodesConfig{}, fmt.Errorf("nodes[%d]: %w", i, err)
		}
		if _, ok := groups[node.AcousticGroupID]; !ok {
			return NodesConfig{}, fmt.Errorf("node %q: acoustic_group_id %q does not reference an acoustic group", node.NodeID, node.AcousticGroupID)
		}
		if node.DefaultSpeechPace == "" {
			node.DefaultSpeechPace = "normal"
		}
		if err := node.validate(); err != nil {
			return NodesConfig{}, fmt.Errorf("node %q: %w", node.NodeID, err)
		}
	}
	return out, nil
}

var collectorNodeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func (n NodeConfig) validate() error {
	if n.CollectTurns && !collectorNodeID.MatchString(n.NodeID) {
		return errors.New("collect_turns requires a path-safe node_id of up to 64 ASCII characters")
	}
	if !validPrivacy(n.PrivacyLevel) {
		return fmt.Errorf("invalid privacy_level %q", n.PrivacyLevel)
	}
	if !validSpeechPace(n.DefaultSpeechPace) {
		return fmt.Errorf("invalid default_speech_pace %q", n.DefaultSpeechPace)
	}
	if err := nonNegative(numericField{"default_vad_silence_ms", n.DefaultVADSilenceMS}); err != nil {
		return err
	}
	if n.SoftFollowUpWaitMS != nil {
		w := *n.SoftFollowUpWaitMS
		if w != 0 && (w < 1500 || w > 15000) {
			return fmt.Errorf("soft_follow_up_wait_ms must be 0 or between 1500 and 15000, got %d", w)
		}
	}
	if n.QuietHours.VolumePct < 0 || n.QuietHours.VolumePct > 100 {
		return fmt.Errorf("quiet_hours.volume_pct must be between 0 and 100, got %d", n.QuietHours.VolumePct)
	}
	if n.QuietHours.Start != "" || n.QuietHours.End != "" {
		for _, clock := range [...]struct{ name, value string }{
			{"start", n.QuietHours.Start}, {"end", n.QuietHours.End},
		} {
			if _, err := time.Parse("15:04", clock.value); err != nil || len(clock.value) != len("15:04") {
				return fmt.Errorf("quiet_hours.%s must use HH:MM, got %q", clock.name, clock.value)
			}
		}
	}
	if n.Bootstrap != nil {
		if err := n.Bootstrap.validate(); err != nil {
			return fmt.Errorf("bootstrap: %w", err)
		}
	}
	return nil
}

func (b *BootstrapConfig) validate() error {
	host := strings.TrimSpace(b.SSHHost)
	if host == "" {
		if b.SSHPort != 0 || strings.TrimSpace(b.SSHUser) != "" || strings.TrimSpace(b.SSHKeyFile) != "" ||
			strings.TrimSpace(b.SSHHostKeySHA256) != "" || strings.TrimSpace(b.Command) != "" {
			return errors.New("ssh_host is required when bootstrap fields are set")
		}
		return nil
	}
	if b.SSHPort < 0 || b.SSHPort > 65535 {
		return fmt.Errorf("ssh_port must be between 1 and 65535, got %d", b.SSHPort)
	}
	keyFile := strings.TrimSpace(b.SSHKeyFile)
	if keyFile == "" || !filepath.IsAbs(keyFile) || strings.ContainsRune(keyFile, '\x00') {
		return errors.New("ssh_key_file must be an absolute path")
	}
	fp := strings.TrimSpace(b.SSHHostKeySHA256)
	if !strings.HasPrefix(fp, "SHA256:") || len(fp) <= len("SHA256:") {
		return errors.New("ssh_host_key_sha256 must be a pinned SHA256:<base64> host key fingerprint")
	}
	if err := nonNegative(
		numericField{"offline_grace_seconds", b.OfflineGraceSeconds},
		numericField{"min_retry_seconds", b.MinRetrySeconds},
		numericField{"max_retry_seconds", b.MaxRetrySeconds},
	); err != nil {
		return err
	}
	if b.MaxRetrySeconds > 0 && b.MinRetrySeconds > b.MaxRetrySeconds {
		return fmt.Errorf("min_retry_seconds (%d) must not exceed max_retry_seconds (%d)", b.MinRetrySeconds, b.MaxRetrySeconds)
	}
	return nil
}

func (c MembersConfig) validate() error {
	unenrolled := c.UnenrolledPolicy
	if !unenrolled.AllowWake || unenrolled.AllowPrivateMemory || unenrolled.AllowMemoryWrites {
		return errors.New("unenrolled_policy must allow wake and prohibit private memory and memory writes")
	}
	for _, scope := range unenrolled.AllowedMemoryScopes {
		switch scope {
		case domain.ScopeRoom, domain.ScopeHousehold, domain.ScopeSession:
		case domain.ScopeMember:
			return errors.New("unenrolled_policy.allowed_memory_scopes must not grant member memory")
		default:
			return fmt.Errorf("unenrolled_policy.allowed_memory_scopes: invalid memory scope %q", scope)
		}
	}
	if err := validatePacing(unenrolled.SpeechPace, unenrolled.VADSilenceMS, unenrolled.MaxFollowUpTurns); err != nil {
		return fmt.Errorf("unenrolled_policy: %w", err)
	}
	for role, defaults := range c.RoleDefaults {
		if !validRole(role) {
			return fmt.Errorf("role_defaults: invalid role %q", role)
		}
		if err := validatePacing(defaults.SpeechPace, defaults.VADSilenceMS, defaults.MaxFollowUpTurns); err != nil {
			return fmt.Errorf("role_defaults[%q]: %w", role, err)
		}
	}
	members := make(map[string]struct{}, len(c.Members))
	haUsers := make(map[string]struct{}, len(c.Members))
	for i, member := range c.Members {
		if err := addID(members, "member_id", member.MemberID); err != nil {
			return fmt.Errorf("members[%d]: %w", i, err)
		}
		if member.HAUserID != "" {
			if _, seen := haUsers[member.HAUserID]; seen {
				return fmt.Errorf("members[%d]: duplicate ha_user_id %q", i, member.HAUserID)
			}
			haUsers[member.HAUserID] = struct{}{}
		}
		if !validRole(member.Role) || member.Role == domain.RoleUnenrolled {
			return fmt.Errorf("member %q: invalid enrolled role %q", member.MemberID, member.Role)
		}
	}
	return nil
}

func (c HAPolicyConfig) validate() error {
	if c.Version != 1 {
		return fmt.Errorf("unsupported policy version %d; expected 1", c.Version)
	}
	for _, dom := range c.ExposedDomains {
		if !validHASlug(dom) {
			return fmt.Errorf("exposed_domains: invalid domain %q", dom)
		}
		if isDeniedDomain(c.DeniedDomains, dom) {
			return fmt.Errorf("exposed_domains: domain %q is denied", dom)
		}
	}
	for _, entityID := range c.ExposedEntities {
		dom, ent, ok := strings.Cut(entityID, ".")
		if !ok || !validHASlug(dom) || !validHASlug(ent) {
			return fmt.Errorf("exposed_entities: expected a valid domain.entity identifier, got %q", entityID)
		}
		if isDeniedDomain(c.DeniedDomains, dom) {
			return fmt.Errorf("exposed_entities: entity %q belongs to denied domain %q", entityID, dom)
		}
	}
	for _, entityID := range c.DeniedEntities {
		dom, ent, ok := strings.Cut(entityID, ".")
		if !ok || !validHASlug(dom) || !validHASlug(ent) {
			return fmt.Errorf("denied_entities: expected a valid domain.entity identifier, got %q", entityID)
		}
	}
	for name, rule := range c.DomainRules {

		if err := validatePolicyScope(fmt.Sprintf("domain_rules[%q]", name), rule.Scope); err != nil {
			return err
		}
		if err := validateNonBlankList(fmt.Sprintf("domain_rules[%q].allowed_rooms", name), rule.AllowedRooms); err != nil {
			return err
		}
		if err := validateNonBlankList(fmt.Sprintf("domain_rules[%q].allowed_nodes", name), rule.AllowedNodes); err != nil {
			return err
		}
		if err := validateParamBounds(fmt.Sprintf("domain_rules[%q]", name), rule.ParamBounds); err != nil {
			return err
		}
	}
	for entityID, rule := range c.EntityRules {
		dom, ent, ok := strings.Cut(entityID, ".")
		if !ok || !validHASlug(dom) || !validHASlug(ent) {
			return fmt.Errorf("entity_rules[%q]: expected a valid domain.entity identifier", entityID)
		}
		if isDeniedDomain(c.DeniedDomains, dom) {
			return fmt.Errorf("entity_rules[%q]: domain %q is denied", entityID, dom)
		}
		domRule, exists := c.DomainRules[dom]
		if !exists {
			return fmt.Errorf("entity_rules[%q]: domain %q is not configured in domain_rules", entityID, dom)
		}
		if domRule.AllowedEntities != nil && !slices.Contains(domRule.AllowedEntities, entityID) {
			return fmt.Errorf("entity_rules[%q]: entity is not listed in domain_rules[%q].allowed_entities", entityID, dom)
		}
		for _, svc := range rule.AllowedServices {
			if !slices.Contains(domRule.AllowedServices, svc) {
				return fmt.Errorf("entity_rules[%q].allowed_services: service %q is not allowed by domain_rules[%q]", entityID, svc, dom)
			}
		}
		if err := validatePolicyScope(fmt.Sprintf("entity_rules[%q]", entityID), rule.Scope); err != nil {
			return err
		}
		if err := validateNonBlankList(fmt.Sprintf("entity_rules[%q].allowed_rooms", entityID), rule.AllowedRooms); err != nil {
			return err
		}
		if err := validateNonBlankList(fmt.Sprintf("entity_rules[%q].allowed_nodes", entityID), rule.AllowedNodes); err != nil {
			return err
		}
		if err := validateParamBounds(fmt.Sprintf("entity_rules[%q]", entityID), rule.ParamBounds); err != nil {
			return err
		}
	}
	for name, script := range c.ApprovedScripts {
		for _, role := range script.AllowedRoles {
			if !validRole(role) {
				return fmt.Errorf("approved_scripts[%q].allowed_roles: invalid role %q", name, role)
			}
		}
		if err := validateNonBlankList(fmt.Sprintf("approved_scripts[%q].allowed_rooms", name), script.AllowedRooms); err != nil {
			return err
		}
		if err := validateNonBlankList(fmt.Sprintf("approved_scripts[%q].allowed_nodes", name), script.AllowedNodes); err != nil {
			return err
		}
	}
	for role, override := range c.RoleOverrides {
		if !validRole(role) {
			return fmt.Errorf("role_overrides: invalid role %q", role)
		}
		if err := validatePolicyScope(fmt.Sprintf("role_overrides[%q]", role), override.Scope); err != nil {
			return err
		}
		for _, privacy := range override.AllowedRoomPrivacy {
			if !validPrivacy(privacy) {
				return fmt.Errorf("role_overrides[%q].allowed_room_privacy: invalid privacy level %q", role, privacy)
			}
		}
	}
	return nil
}

func validatePolicyScope(prefix, scope string) error {
	if scope != "" && scope != "current_room_only" {
		return fmt.Errorf("%s: invalid scope %q", prefix, scope)
	}
	return nil
}

func validateNonBlankList(field string, values []string) error {
	for _, v := range values {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%s: entries must not be empty", field)
		}
	}
	return nil
}

func validateParamBounds(prefix string, bounds map[string]ParamBoundsConfig) error {
	for param, b := range bounds {
		if math.IsNaN(b.Min) || math.IsNaN(b.Max) || math.IsInf(b.Min, 0) || math.IsInf(b.Max, 0) || b.Min < 0 || b.Max < b.Min {
			return fmt.Errorf("%s.param_bounds[%q]: expected finite bounds with 0 <= min <= max", prefix, param)
		}
	}
	return nil
}

func isDeniedDomain(configured []string, dom string) bool {
	switch dom {
	case "lock", "cover", "camera", "alarm_control_panel", "hassio", "update":
		return true
	}
	return slices.Contains(configured, dom)
}

func validHASlug(value string) bool {
	if value == "" {
		return false
	}
	for i := range len(value) {
		c := value[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func addID(seen map[string]struct{}, field, id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	if _, ok := seen[id]; ok {
		return fmt.Errorf("duplicate %s %q", field, id)
	}
	seen[id] = struct{}{}
	return nil
}

func valueOr(value *int, fallback int) int {
	if value == nil {
		return fallback
	}
	return *value
}

type numericField struct {
	name  string
	value int
}

func nonNegative(fields ...numericField) error {
	for _, field := range fields {
		if field.value < 0 {
			return fmt.Errorf("%s must be non-negative, got %d", field.name, field.value)
		}
	}
	return nil
}

func validatePacing(pace string, vadMS, followUpTurns int) error {
	if pace != "" && !validSpeechPace(pace) {
		return fmt.Errorf("invalid speech_pace %q", pace)
	}
	return nonNegative(numericField{"vad_silence_ms", vadMS}, numericField{"max_follow_up_turns", followUpTurns})
}

func validSpeechPace(pace string) bool {
	return pace == "normal" || pace == "clear_slow"
}

func validRole(role domain.Role) bool {
	switch role {
	case domain.RoleAdult, domain.RoleSenior, domain.RoleChild, domain.RoleUnenrolled:
		return true
	default:
		return false
	}
}

func validPrivacy(privacy domain.PrivacyLevel) bool {
	switch privacy {
	case domain.PrivacyPublic, domain.PrivacyPrivate, domain.PrivacyChild:
		return true
	default:
		return false
	}
}
