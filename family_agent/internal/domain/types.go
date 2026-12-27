package domain

import (
	"slices"
	"time"
)

type Role string

const (
	RoleAdult      Role = "adult"
	RoleSenior     Role = "senior"
	RoleChild      Role = "child"
	RoleUnenrolled Role = "unenrolled"
)

func (r Role) Valid() bool {
	switch r {
	case RoleAdult, RoleSenior, RoleChild, RoleUnenrolled:
		return true
	default:
		return false
	}
}

type NodeChannel string

const (
	ChannelSatellite NodeChannel = "satellite"
	ChannelHAUI      NodeChannel = "ha_ui"
)

type PrivacyLevel string

const (
	PrivacyPublic  PrivacyLevel = "public"
	PrivacyPrivate PrivacyLevel = "private"
	PrivacyChild   PrivacyLevel = "child"
)

func (p PrivacyLevel) Valid() bool {
	switch p {
	case PrivacyPublic, PrivacyPrivate, PrivacyChild:
		return true
	default:
		return false
	}
}

type IdentityKind string

const (
	IdentityIdentified IdentityKind = "identified"
	IdentityAmbiguous  IdentityKind = "ambiguous"
	IdentityUnenrolled IdentityKind = "unenrolled"
)

func (k IdentityKind) Valid() bool {
	switch k {
	case IdentityIdentified, IdentityAmbiguous, IdentityUnenrolled:
		return true
	default:
		return false
	}
}

type MemoryScope string

const (
	ScopeRoom      MemoryScope = "room"
	ScopeHousehold MemoryScope = "household"
	ScopeMember    MemoryScope = "member"
	ScopeSession   MemoryScope = "session"
)

func (s MemoryScope) Valid() bool {
	switch s {
	case ScopeRoom, ScopeHousehold, ScopeMember, ScopeSession:
		return true
	default:
		return false
	}
}

type Sensitivity string

const (
	SensitivityNormal  Sensitivity = "normal"
	SensitivityPrivate Sensitivity = "private"
)

func (s Sensitivity) Valid() bool {
	return s == SensitivityNormal || s == SensitivityPrivate
}

type ScopeTarget struct {
	Scope   MemoryScope
	OwnerID string
}

type QuietWindow struct {
	Start     string // HH:MM local household time, empty if disabled.
	End       string
	VolumePct int
}

// IsActive reports whether the local clock time is in [Start, End), wrapping at midnight when End precedes Start.
func (w QuietWindow) IsActive(localNow time.Time) bool {
	const layout = "15:04"
	if len(w.Start) != len(layout) || len(w.End) != len(layout) {
		return false
	}
	start, err := time.Parse(layout, w.Start)
	if err != nil {
		return false
	}
	end, err := time.Parse(layout, w.End)
	if err != nil {
		return false
	}

	hour, minute, _ := localNow.Clock()
	nowMinute := hour*60 + minute
	startMinute := start.Hour()*60 + start.Minute()
	endMinute := end.Hour()*60 + end.Minute()
	if startMinute > endMinute {
		return nowMinute >= startMinute || nowMinute < endMinute
	}
	return nowMinute >= startMinute && nowMinute < endMinute
}

// NodeProfile describes spatial placement, acoustic grouping, privacy ceiling, and pacing defaults, not speaker authority.
type NodeProfile struct {
	Channel                      NodeChannel
	VerifyWakeSpeaker            bool
	NodeID                       string
	HAMAC                        string // Optional Wi-Fi/Ethernet MAC for collision-free HA device area sync.
	HADeviceName                 string // Optional HA device name/slug hint for area sync.
	RoomID                       string
	HAAreaID                     string
	AcousticGroupID              string
	PrivacyLevel                 PrivacyLevel
	DefaultSpeechPace            string
	DefaultVADSilenceMS          int
	SoftFollowUpWaitMS           int // -1 = inherit hub default, 0 = disabled, >0 = ms window after normal turns.
	QuietHours                   QuietWindow
	OccupancyEntity              string // Anonymous room occupancy; never identifies a member.
	AmbientMediaEntities         []string

	AmbientMediaInactiveSwitches []string
}

// IsHAUI reports whether the turn originates from an authenticated Home Assistant UI session
// rather than a physical room-bound voice satellite.
func (n NodeProfile) IsHAUI() bool {
	return n.Channel == ChannelHAUI
}

// WriteAuthority is derived by the server from the identity and node and constrains memory mutations.
type WriteAuthority struct {
	AllowedWriteScopes []ScopeTarget
	AllowPrivateWrite  bool
	CanSupersede       bool
	SourceNodeID       string
	SourceTurnID       string
}

// CanWriteScope reports whether the exact scope and owner pair is authorized for writing.
func (a WriteAuthority) CanWriteScope(scope MemoryScope, ownerID string) bool {
	return slices.Contains(a.AllowedWriteScopes, ScopeTarget{Scope: scope, OwnerID: ownerID})
}

func (a WriteAuthority) HasWriteScopes() bool {
	return len(a.AllowedWriteScopes) > 0
}

type Policy struct {
	AllowedReadScopes  []ScopeTarget
	AllowPrivateMemory bool
	WriteAuthority     WriteAuthority
	SpeechPace         string
	VADSilenceMS       int
	MaxFollowUpTurns   int
	ToolRole           Role
}

// HasReadScope reports whether the exact scope and owner pair is authorized for reading.
func (p Policy) HasReadScope(scope MemoryScope, ownerID string) bool {
	return slices.Contains(p.AllowedReadScopes, ScopeTarget{Scope: scope, OwnerID: ownerID})
}

// SpeakerSummary carries informational identity metadata (such as who spoke the
// wake word) for conversational persona only; it never confers policy authority.
type SpeakerSummary struct {
	Kind        IdentityKind
	MemberID    string
	DisplayName string
	Role        Role
}

type SpeakerContext struct {
	Kind        IdentityKind
	MemberID    string // Non-empty only for identified speakers.
	DisplayName string
	Role        Role
	Confidence  float64
	Source      string
	Policy      Policy
}

type TargetSpec struct {
	Scope    string
	TargetID string
	Priority string
}
