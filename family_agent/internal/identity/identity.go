package identity

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
)

// VoicePrincipal deliberately carries no authority across audio segments.
// A nil prior means command-only verification, not an unknown speaker.
type VoicePrincipal struct {
	Kind     domain.IdentityKind
	MemberID string
}

const VoiceConflict = "voice_conflict"

type IdentityInput struct {
	Node       domain.NodeProfile
	HAUserID   string // Set only by an authenticated Home Assistant transport.
	AudioPCM16 []byte
	Prior      *VoicePrincipal
	TurnID     string
}

type MemberRecord struct {
	MemberID              string
	DisplayName           string
	Role                  domain.Role
	HAUserID              string
	RoomPresenceEntity    string
	FallbackNotifyService string
	SpeechPace            string
	VADSilenceMS          int
	NoMemoryProfile       bool
	Active                bool
	CreatedAt             time.Time
}

type Resolver interface {
	Resolve(ctx context.Context, in IdentityInput) domain.SpeakerContext
	UpsertMember(ctx context.Context, m MemberRecord) error
	GetMember(ctx context.Context, memberID string) (MemberRecord, bool, error)
	ListMembers(ctx context.Context) ([]MemberRecord, error)
	EnrollSample(ctx context.Context, memberID string, pcm16k []byte) error
}

type StoreResolver struct {
	db          *store.DB
	cfg         config.MembersConfig
	embedder    VoiceprintEmbedder
	vpThreshold float64
	vpMargin    float64
	vpPairMode  string
}

var _ Resolver = (*StoreResolver)(nil)

func NewStoreResolver(db *store.DB, cfg config.MembersConfig) *StoreResolver {
	return &StoreResolver{
		db:          db,
		cfg:         cfg,
		vpThreshold: defaultVoiceprintThreshold,
		vpMargin:    defaultVoiceprintMargin,
	}
}

// ConfigureVoiceprint selects the same validated provider for live and offline resolution.
func (r *StoreResolver) ConfigureVoiceprint(cfg config.VoiceprintConfig) VoiceprintEmbedder {
	var emb VoiceprintEmbedder
	if cfg.Enabled {
		switch cfg.Adapter {
		case "spectral":
			emb = NewSpectralEmbedder()
		case "onnx_cmd":
			emb = NewCommandONNXEmbedder(cfg.ModelVersion, cfg.Command, cfg.Args...)
		}
	}
	r.SetVoiceprintEmbedder(emb, cfg.Threshold, cfg.Margin)
	r.vpPairMode = strings.TrimSpace(cfg.PairMode)
	return emb
}

func (r *StoreResolver) SeedFromConfig(ctx context.Context) error {
	if len(r.cfg.Members) == 0 {
		return nil
	}
	return r.db.WithTx(ctx, func(tx *sql.Tx) error {
		createdAt := time.Now()
		for _, member := range r.cfg.Members {
			defaults := r.cfg.RoleDefaults[member.Role]
			if err := writeMember(ctx, tx, `INSERT INTO members `+memberValues+` ON CONFLICT(member_id) DO NOTHING`, MemberRecord{
				MemberID:              member.MemberID,
				DisplayName:           member.DisplayName,
				Role:                  member.Role,
				HAUserID:              member.HAUserID,
				RoomPresenceEntity:    member.RoomPresenceEntity,
				FallbackNotifyService: member.FallbackNotifyService,
				SpeechPace:            defaults.SpeechPace,
				VADSilenceMS:          defaults.VADSilenceMS,
				NoMemoryProfile:       !member.HasMemoryProfile(),
				Active:                true,
				CreatedAt:             createdAt,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *StoreResolver) Resolve(ctx context.Context, in IdentityInput) domain.SpeakerContext {
	if in.HAUserID != "" {
		var member MemberRecord
		var memProfile int
		err := r.db.SQL().QueryRowContext(ctx, `
			SELECT member_id, display_name, role, speech_pace, vad_silence_ms, memory_profile
			FROM members WHERE ha_user_id = ? AND active = 1`, in.HAUserID).
			Scan(&member.MemberID, &member.DisplayName, &member.Role, &member.SpeechPace, &member.VADSilenceMS, &memProfile)
		if err == nil {
			member.NoMemoryProfile = memProfile == 0
			return r.identifiedContext(in, member)
		}
		if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			slog.WarnContext(ctx, "could not look up authenticated speaker", "error", err)
		}
	}
	current, ok := r.resolveByVoiceprint(ctx, in)
	if !ok {
		current = r.unverifiedContext(in, domain.IdentityUnenrolled, "fallback")
	}
	if prior := in.Prior; prior != nil {
		if r.vpPairMode == "trust_enrolled" {
			// Trust whichever enrolled household member is positively identified,
			// preferring the command speaker (with their own role) and falling
			// back to the identified wake/prior speaker when the command is too
			// short or quiet to re-verify on its own.
			if current.Kind == domain.IdentityIdentified {
				return current
			}
			if prior.Kind == domain.IdentityIdentified && prior.MemberID != "" {
				if member, found, err := r.GetMember(ctx, prior.MemberID); err == nil && found && member.Active {
					out := r.identifiedContext(in, member)
					out.Source = "voiceprint_prior"
					out.Confidence = 0
					return out
				}
			}
			return current
		}
		if prior.Kind == domain.IdentityIdentified {
			// Only a different identified member is a conflict. Weak or missing
			// command evidence cannot borrow the prior speaker's authority.
			if current.Kind != domain.IdentityIdentified {
				return r.unverifiedContext(in, domain.IdentityAmbiguous, "unverified_command")
			}
			if prior.MemberID != current.MemberID {
				return r.unverifiedContext(in, domain.IdentityAmbiguous, VoiceConflict)
			}
		} else if current.Kind == domain.IdentityIdentified {
			return r.unverifiedContext(in, domain.IdentityAmbiguous, "unverified_initiator")
		}
	}
	return current
}

// BuildAmbiguousContext gives a borderline voiceprint match no member authority.
func (r *StoreResolver) BuildAmbiguousContext(in IdentityInput) domain.SpeakerContext {
	return r.unverifiedContext(in, domain.IdentityAmbiguous, "voiceprint")
}

func (r *StoreResolver) unverifiedContext(in IdentityInput, kind domain.IdentityKind, source string) domain.SpeakerContext {
	cfg := r.cfg.UnenrolledPolicy
	configured := cfg.AllowedMemoryScopes
	if configured == nil {
		configured = []domain.MemoryScope{domain.ScopeRoom, domain.ScopeHousehold, domain.ScopeSession}
	}
	var readScopes []domain.ScopeTarget
	if in.Node.RoomID != "" && slices.Contains(configured, domain.ScopeRoom) {
		readScopes = append(readScopes, domain.ScopeTarget{Scope: domain.ScopeRoom, OwnerID: in.Node.RoomID})
	}
	if slices.Contains(configured, domain.ScopeHousehold) {
		readScopes = append(readScopes, domain.ScopeTarget{Scope: domain.ScopeHousehold, OwnerID: "household"})
	}
	if slices.Contains(configured, domain.ScopeSession) {
		readScopes = append(readScopes, domain.ScopeTarget{Scope: domain.ScopeSession})
	}
	return domain.SpeakerContext{
		Kind:   kind,
		Role:   domain.RoleUnenrolled,
		Source: source,
		Policy: domain.Policy{
			AllowedReadScopes: readScopes,
			WriteAuthority: domain.WriteAuthority{
				SourceNodeID: in.Node.NodeID,
				SourceTurnID: in.TurnID,
			},
			SpeechPace:       cmp.Or(cfg.SpeechPace, in.Node.DefaultSpeechPace),
			VADSilenceMS:     cmp.Or(cfg.VADSilenceMS, in.Node.DefaultVADSilenceMS),
			MaxFollowUpTurns: cmp.Or(cfg.MaxFollowUpTurns, 4),
			ToolRole:         domain.RoleUnenrolled,
		},
	}
}

func (r *StoreResolver) identifiedContext(in IdentityInput, member MemberRecord) domain.SpeakerContext {
	room := domain.ScopeTarget{Scope: domain.ScopeRoom, OwnerID: in.Node.RoomID}
	household := domain.ScopeTarget{Scope: domain.ScopeHousehold, OwnerID: "household"}
	personal := domain.ScopeTarget{Scope: domain.ScopeMember, OwnerID: member.MemberID}
	session := domain.ScopeTarget{Scope: domain.ScopeSession}
	readScopes := []domain.ScopeTarget{room, household, session}
	allowPrivate := false
	writeAuthority := domain.WriteAuthority{
		SourceNodeID: in.Node.NodeID,
		SourceTurnID: in.TurnID,
	}
	if !member.NoMemoryProfile {
		readScopes = []domain.ScopeTarget{room, household, personal, session}
		allowPrivate = in.Node.PrivacyLevel == domain.PrivacyPrivate
		writeAuthority.AllowPrivateWrite = allowPrivate
		switch member.Role {
		case domain.RoleAdult, domain.RoleSenior:
			writeAuthority.AllowedWriteScopes = []domain.ScopeTarget{personal, household, room}
			writeAuthority.CanSupersede = true
		case domain.RoleChild:
			writeAuthority.AllowedWriteScopes = []domain.ScopeTarget{personal}
		}
	}

	defaults := r.cfg.RoleDefaults[member.Role]
	return domain.SpeakerContext{
		Kind:        domain.IdentityIdentified,
		MemberID:    member.MemberID,
		DisplayName: member.DisplayName,
		Role:        member.Role,
		Confidence:  1,
		Source:      "ha_user",
		Policy: domain.Policy{
			AllowedReadScopes:  readScopes,
			AllowPrivateMemory: allowPrivate,
			WriteAuthority:     writeAuthority,
			SpeechPace:         cmp.Or(member.SpeechPace, defaults.SpeechPace, in.Node.DefaultSpeechPace),
			VADSilenceMS:       cmp.Or(member.VADSilenceMS, defaults.VADSilenceMS, in.Node.DefaultVADSilenceMS),
			MaxFollowUpTurns:   cmp.Or(defaults.MaxFollowUpTurns, 6),
			ToolRole:           member.Role,
		},
	}
}

func (r *StoreResolver) UpsertMember(ctx context.Context, m MemberRecord) error {
	return writeMember(ctx, r.db.SQL(), `INSERT INTO members `+memberValues+`
		ON CONFLICT (member_id) DO UPDATE SET
			display_name = excluded.display_name,
			role = excluded.role,
			ha_user_id = excluded.ha_user_id,
			room_presence_entity = excluded.room_presence_entity,
			fallback_notify_service = excluded.fallback_notify_service,
			speech_pace = excluded.speech_pace,
			vad_silence_ms = excluded.vad_silence_ms,
			memory_profile = excluded.memory_profile,
			active = excluded.active`, m)
}

type memberExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

const memberValues = `(member_id, display_name, role, ha_user_id, room_presence_entity,
	fallback_notify_service, speech_pace, vad_silence_ms, memory_profile, active, created_at)
	VALUES (?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?)`

func writeMember(ctx context.Context, db memberExecer, statement string, m MemberRecord) error {
	if strings.TrimSpace(m.MemberID) == "" {
		return errors.New("member_id must not be empty")
	}
	if m.SpeechPace != "" && m.SpeechPace != "normal" && m.SpeechPace != "clear_slow" {
		return fmt.Errorf("member %q: invalid speech_pace %q", m.MemberID, m.SpeechPace)
	}
	if m.VADSilenceMS < 0 {
		return fmt.Errorf("member %q: vad_silence_ms must be non-negative", m.MemberID)
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now()
	}
	memProfile := 1
	if m.NoMemoryProfile {
		memProfile = 0
	}
	_, err := db.ExecContext(ctx, statement,
		m.MemberID, m.DisplayName, m.Role, m.HAUserID, m.RoomPresenceEntity,
		m.FallbackNotifyService, m.SpeechPace, m.VADSilenceMS, memProfile, m.Active, store.FormatTime(m.CreatedAt))
	if err != nil {
		return fmt.Errorf("write member %q: %w", m.MemberID, err)
	}
	return nil
}

const selectMember = `SELECT member_id, display_name, role, COALESCE(ha_user_id, ''),
	COALESCE(room_presence_entity, ''), COALESCE(fallback_notify_service, ''),
	speech_pace, vad_silence_ms, memory_profile, active, created_at FROM members`

func scanMember(row interface{ Scan(...any) error }) (MemberRecord, error) {
	var m MemberRecord
	var memProfile int
	var createdAt string
	if err := row.Scan(&m.MemberID, &m.DisplayName, &m.Role, &m.HAUserID, &m.RoomPresenceEntity,
		&m.FallbackNotifyService, &m.SpeechPace, &m.VADSilenceMS, &memProfile, &m.Active, &createdAt); err != nil {
		return MemberRecord{}, err
	}
	m.NoMemoryProfile = memProfile == 0
	var err error
	m.CreatedAt, err = store.ParseTime(createdAt)
	if err != nil {
		return MemberRecord{}, fmt.Errorf("member %q: parse created_at: %w", m.MemberID, err)
	}
	return m, nil
}

func (r *StoreResolver) GetMember(ctx context.Context, memberID string) (MemberRecord, bool, error) {
	m, err := scanMember(r.db.SQL().QueryRowContext(ctx, selectMember+` WHERE member_id = ?`, memberID))
	if errors.Is(err, sql.ErrNoRows) {
		return MemberRecord{}, false, nil
	}
	if err != nil {
		return MemberRecord{}, false, fmt.Errorf("get member %q: %w", memberID, err)
	}
	return m, true, nil
}

func (r *StoreResolver) ListMembers(ctx context.Context) ([]MemberRecord, error) {
	rows, err := r.db.SQL().QueryContext(ctx, selectMember+` ORDER BY member_id`)
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	defer rows.Close()
	var members []MemberRecord
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, fmt.Errorf("list members: %w", err)
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	return members, nil
}

func (r *StoreResolver) EnrollSample(ctx context.Context, memberID string, pcm16k []byte) error {
	_, err := r.EnrollSampleWithSource(ctx, memberID, pcm16k, "")
	return err
}
