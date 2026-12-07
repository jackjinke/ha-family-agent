// Package node owns household topology, wake arbitration, and announcement routing.
package node

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
)

type WakeClaim struct {
	NodeID          string
	AcousticGroupID string
	SpeechRMSdB     float64
	NoiseFloordB    float64
	ReceivedAt      time.Time // Trusted hub receive time, never the node's wall clock.
}

func (c WakeClaim) SNRdB() (float64, bool) {
	snr := c.SpeechRMSdB - c.NoiseFloordB
	if math.IsNaN(snr) || math.IsInf(snr, 0) {
		return 0, false
	}
	return snr, true
}

type ElectionResult struct {
	Won          bool
	GroupID      string
	WinnerNodeID string
	LeaseID      string
	Generation   uint64
	ExpiresAt    time.Time
	Reason       string
}

type AnnouncementRoute struct {
	Nodes          []domain.NodeProfile
	FallbackNotify string
	Deferred       bool
}

type Manager interface {
	ClaimWake(ctx context.Context, claim WakeClaim) (ElectionResult, error)
	RenewLease(leaseID string) bool
	RenewLeaseWithTTL(leaseID string) (time.Duration, bool)
	IsLeaseActive(leaseID string) bool
	LeaseTTL(leaseID string) (time.Duration, bool)
	LeaseGeneration(leaseID string) (uint64, bool)
	GroupGeneration(groupID string) uint64
	ReleaseLease(leaseID string)
	Profile(nodeID string) (domain.NodeProfile, bool)
	ProfileByAssistEntity(assistEntityID string) (domain.NodeProfile, bool)
	ListProfiles() []domain.NodeProfile
	SetNodeOnline(nodeID string, online bool)
	RecordMemberPresence(memberID, nodeID string, at time.Time)
	RouteAnnouncement(ctx context.Context, spec domain.TargetSpec) (AnnouncementRoute, error)
}

var _ Manager = (*HubManager)(nil)

type nodeState struct {
	profile domain.NodeProfile
	group   *acousticGroup
	online  bool
}

type HubManager struct {
	db  *store.DB
	bus homebus.Bus
	tz  *time.Location

	// Topology and group timing are immutable after construction.
	nodes    []nodeState // Sorted by node ID for stable representative selection.
	byID     map[string]*nodeState
	byAssist map[string]*nodeState
	groups   map[string]*acousticGroup

	mu       sync.Mutex // Guards clock, online status, arbitration, and member presence.
	now      func() time.Time
	leases   map[string]*acousticGroup
	presence map[string]presenceHistory
}

func NewHubManager(db *store.DB, bus homebus.Bus, cfg config.NodesConfig, tz *time.Location) *HubManager {
	if tz == nil {
		tz = time.UTC
	}
	m := &HubManager{
		db:       db,
		bus:      bus,
		tz:       tz,
		nodes:    make([]nodeState, len(cfg.Nodes)),
		byID:     make(map[string]*nodeState, len(cfg.Nodes)),
		byAssist: make(map[string]*nodeState, len(cfg.Nodes)),
		groups:   make(map[string]*acousticGroup, len(cfg.AcousticGroups)),
		now:      time.Now,
		leases:   make(map[string]*acousticGroup),
		presence: make(map[string]presenceHistory),
	}
	for _, group := range cfg.AcousticGroups {
		if group.ElectionWindowMS == 0 {
			group.ElectionWindowMS = 150
		}
		m.groups[group.GroupID] = &acousticGroup{
			id:       group.GroupID,
			window:   time.Duration(group.ElectionWindowMS) * time.Millisecond,
			cooldown: time.Duration(group.CooldownMS) * time.Millisecond,
			leaseTTL: time.Duration(group.LeaseTTLSeconds) * time.Second,
		}
	}
	for i, n := range cfg.Nodes {
		m.nodes[i] = nodeState{profile: n.ToDomain(), group: m.groups[n.AcousticGroupID], online: true}
	}
	slices.SortStableFunc(m.nodes, func(a, b nodeState) int {
		return strings.Compare(a.profile.NodeID, b.profile.NodeID)
	})
	for i := range m.nodes {
		n := &m.nodes[i]
		m.byID[n.profile.NodeID] = n
		if assistID := n.profile.AssistEntityID; assistID != "" && m.byAssist[assistID] == nil {
			m.byAssist[assistID] = n
		}
		if n.group != nil {
			n.group.onlineNodes++
		}
	}
	return m
}

// SeedFromConfig replaces the persisted topology as one transaction, without changing live node state.
func (m *HubManager) SeedFromConfig(ctx context.Context) error {
	if m.db == nil {
		return fmt.Errorf("seed node topology: no store configured")
	}
	updatedAt := store.FormatTime(m.clockNow())
	return m.db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM nodes`); err != nil {
			return fmt.Errorf("clear persisted nodes: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM acoustic_groups`); err != nil {
			return fmt.Errorf("clear persisted acoustic groups: %w", err)
		}
		for _, group := range m.groups {
			if _, err := tx.ExecContext(ctx, `INSERT INTO acoustic_groups
				(group_id, election_window_ms, cooldown_ms, lease_ttl_seconds)
				VALUES (?, ?, ?, ?)`, group.id, group.window.Milliseconds(),
				group.cooldown.Milliseconds(), group.leaseTTL/time.Second); err != nil {
				return fmt.Errorf("seed acoustic group %q: %w", group.id, err)
			}
		}
		for i := range m.nodes {
			n := &m.nodes[i].profile
			if _, err := tx.ExecContext(ctx, `INSERT INTO nodes
				(node_id, room_id, ha_area_id, acoustic_group_id, privacy_level,
				 default_speech_pace, default_vad_silence_ms, quiet_start, quiet_end,
				 quiet_volume_pct, occupancy_entity, assist_entity_id, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, NULLIF(?, ''), ?, ?)`,
				n.NodeID, n.RoomID, n.HAAreaID, n.AcousticGroupID, n.PrivacyLevel, n.DefaultSpeechPace,
				n.DefaultVADSilenceMS, n.QuietHours.Start, n.QuietHours.End, n.QuietHours.VolumePct,
				n.OccupancyEntity, n.AssistEntityID, updatedAt); err != nil {
				return fmt.Errorf("seed node %q: %w", n.NodeID, err)
			}
		}
		return nil
	})
}

// SetClock supplies the hub clock for receive times, lease deadlines, and local routing decisions.
func (m *HubManager) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now == nil {
		now = time.Now
	}
	m.now = now
}

func (m *HubManager) clockNow() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.now()
}

func (m *HubManager) Profile(nodeID string) (domain.NodeProfile, bool) {
	if n := m.byID[nodeID]; n != nil {
		return n.profile, true
	}
	return domain.NodeProfile{}, false
}

func (m *HubManager) ProfileByAssistEntity(assistEntityID string) (domain.NodeProfile, bool) {
	if n := m.byAssist[assistEntityID]; n != nil {
		return n.profile, true
	}
	return domain.NodeProfile{}, false
}

func (m *HubManager) ListProfiles() []domain.NodeProfile {
	profiles := make([]domain.NodeProfile, len(m.nodes))
	for i := range m.nodes {
		profiles[i] = m.nodes[i].profile
	}
	return profiles
}
