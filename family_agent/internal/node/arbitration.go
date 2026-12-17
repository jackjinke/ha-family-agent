package node

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
)

const snrTieBand = 1.5

type acousticGroup struct {
	id       string
	window   time.Duration
	cooldown time.Duration
	leaseTTL time.Duration

	onlineNodes   int
	ballot        *wakeBallot
	lease         wakeLease
	generation    uint64
	cooldownUntil time.Time
}

type wakeLease struct {
	id         string
	node       *nodeState
	generation uint64
	expiresAt  time.Time
}

func (l wakeLease) active(now time.Time) bool {
	return l.id != "" && now.Before(l.expiresAt)
}

type wakeContender struct {
	node       *nodeState
	ctx        context.Context
	receivedAt time.Time
	snr        float64
}

type wakeBallot struct {
	deadline time.Time
	timer    *time.Timer
	done     chan struct{}
	claims   []wakeContender
	perNode  map[*nodeState]int

	// Published once, before closing done.
	winner int
	result ElectionResult
}

func (m *HubManager) ClaimWake(ctx context.Context, claim WakeClaim) (ElectionResult, error) {
	m.mu.Lock()
	b, index, result, err := m.claimWakeLocked(ctx, claim)
	m.mu.Unlock()
	if b == nil {
		return result, err
	}

	select {
	case <-b.done:
		if err := ctx.Err(); err != nil && b.winner != index {
			return ElectionResult{}, err
		}
		return b.resultFor(index), nil
	case <-ctx.Done():
		m.mu.Lock()
		defer m.mu.Unlock()
		if n := b.claims[index].node; n != nil && n.group.ballot == b {
			b.remove(index)
			m.closeReadyBallot(n.group, b, m.now())
		} else if b.winner == index {
			// A completed award wins the cancellation race so its owner can release it.
			return b.result, nil
		}
		return ElectionResult{}, ctx.Err()
	}
}

func (m *HubManager) claimWakeLocked(ctx context.Context, claim WakeClaim) (*wakeBallot, int, ElectionResult, error) {
	now := m.now()
	if claim.ReceivedAt.IsZero() {
		claim.ReceivedAt = now
	}
	snr, ok := claim.SNRdB()
	if !ok {
		return nil, 0, ElectionResult{GroupID: claim.AcousticGroupID, Reason: "invalid_signal"}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, ElectionResult{}, err
	}
	n := m.byID[claim.NodeID]
	if n == nil {
		return nil, 0, ElectionResult{}, fmt.Errorf("wake claim from unknown node %q", claim.NodeID)
	}
	group := n.group
	if group == nil {
		return nil, 0, ElectionResult{}, fmt.Errorf("node %q has unknown acoustic group %q", claim.NodeID, n.profile.AcousticGroupID)
	}
	if claim.AcousticGroupID != "" && claim.AcousticGroupID != group.id {
		return nil, 0, ElectionResult{}, fmt.Errorf("node %q belongs to acoustic group %q, not %q", claim.NodeID, group.id, claim.AcousticGroupID)
	}

	if group.ballot != nil && !now.Before(group.ballot.deadline) {
		m.closeBallot(group, group.ballot, now)
	}
	if !n.online || group.lease.active(now) || now.Before(group.cooldownUntil) {
		return nil, 0, ElectionResult{GroupID: group.id, Reason: "group_busy"}, nil
	}
	b := group.ballot
	if b == nil {
		if group.onlineNodes <= 1 {
			return nil, 0, m.awardLease(group, n, now, "single_node"), nil
		}
		b = &wakeBallot{
			deadline: now.Add(group.window),
			done:     make(chan struct{}),
			claims:   make([]wakeContender, 0, group.onlineNodes),
			perNode:  make(map[*nodeState]int, group.onlineNodes),
			winner:   -1,
		}
		group.ballot = b
		b.timer = time.AfterFunc(group.window, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if group.ballot == b {
				m.closeBallot(group, b, m.now())
			}
		})
	}
	index := len(b.claims)
	b.claims = append(b.claims, wakeContender{node: n, ctx: ctx, receivedAt: claim.ReceivedAt, snr: snr})
	b.perNode[n]++
	m.closeReadyBallot(group, b, now)
	return b, index, ElectionResult{}, nil
}

func (b *wakeBallot) remove(index int) {
	n := b.claims[index].node
	if b.perNode[n] == 1 {
		delete(b.perNode, n)
	} else {
		b.perNode[n]--
	}
	b.claims[index] = wakeContender{}
}

func (b *wakeBallot) removeCanceled() {
	for i, c := range b.claims {
		if c.node != nil && c.ctx.Err() != nil {
			b.remove(i)
		}
	}
}

func (m *HubManager) closeReadyBallot(group *acousticGroup, b *wakeBallot, now time.Time) {
	b.removeCanceled()
	if len(b.perNode) == 0 || len(b.perNode) == group.onlineNodes || !now.Before(b.deadline) {
		m.closeBallot(group, b, now)
	}
}

func (m *HubManager) closeBallot(group *acousticGroup, b *wakeBallot, now time.Time) {
	b.timer.Stop()
	group.ballot = nil
	b.removeCanceled()

	maxSNR := math.Inf(-1)
	for _, c := range b.claims {
		if c.node != nil {
			maxSNR = max(maxSNR, c.snr)
		}
	}
	candidates := 0
	for i, c := range b.claims {
		if c.node == nil || maxSNR-c.snr > snrTieBand {
			continue
		}
		candidates++
		if b.winner < 0 || precedes(c, b.claims[b.winner]) {
			b.winner = i
		}
	}
	if b.winner >= 0 {
		reason := "highest_snr"
		if candidates > 1 {
			reason = "tie_earliest"
		}
		b.result = m.awardLease(group, b.claims[b.winner].node, now, reason)
	} else {
		b.result.GroupID = group.id
	}
	close(b.done)
}

func precedes(a, b wakeContender) bool {
	if cmp := a.receivedAt.Compare(b.receivedAt); cmp != 0 {
		return cmp < 0
	}
	return a.node.profile.NodeID < b.node.profile.NodeID
}

func (b *wakeBallot) resultFor(index int) ElectionResult {
	if index == b.winner {
		return b.result
	}
	return ElectionResult{
		GroupID:      b.result.GroupID,
		WinnerNodeID: b.result.WinnerNodeID,
		Generation:   b.result.Generation,
		Reason:       "lost_election",
	}
}

func (m *HubManager) awardLease(group *acousticGroup, n *nodeState, now time.Time, reason string) ElectionResult {
	if group.lease.id != "" {
		delete(m.leases, group.lease.id)
	}
	group.generation++
	lease := wakeLease{
		id:         domain.NewID("lease"),
		node:       n,
		generation: group.generation,
		expiresAt:  now.Add(group.leaseTTL),
	}
	group.lease = lease
	m.leases[lease.id] = group
	group.cooldownUntil = now.Add(group.cooldown)
	return ElectionResult{
		Won: true, GroupID: group.id, WinnerNodeID: n.profile.NodeID,
		LeaseID: lease.id, Generation: lease.generation, ExpiresAt: lease.expiresAt, Reason: reason,
	}
}

func (m *HubManager) RenewLease(leaseID string) bool {
	_, ok := m.RenewLeaseWithTTL(leaseID)
	return ok
}

// RenewLeaseWithTTL extends an active wake lease and returns its full renewal period.
func (m *HubManager) RenewLeaseWithTTL(leaseID string) (time.Duration, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	group := m.leases[leaseID]
	if group == nil {
		return 0, false
	}
	now := m.now()
	m.expireLeaseLocked(group, now)
	if group.lease.id != leaseID {
		return 0, false
	}
	group.lease.expiresAt = now.Add(group.leaseTTL)
	return group.leaseTTL, true
}

func (m *HubManager) IsLeaseActive(leaseID string) bool {
	_, ok := m.LeaseTTL(leaseID)
	return ok
}

// LeaseTTL returns the configured renewal period for an active wake lease.
func (m *HubManager) LeaseTTL(leaseID string) (time.Duration, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	group := m.leases[leaseID]
	if group == nil {
		return 0, false
	}
	m.expireLeaseLocked(group, m.now())
	if group.lease.id != leaseID {
		return 0, false
	}
	return group.leaseTTL, true
}

// LeaseGeneration returns the election generation for an active wake lease.
func (m *HubManager) LeaseGeneration(leaseID string) (uint64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	group := m.leases[leaseID]
	if group == nil {
		return 0, false
	}
	m.expireLeaseLocked(group, m.now())
	if group.lease.id != leaseID {
		return 0, false
	}
	return group.lease.generation, true
}

// GroupGeneration returns the latest election generation observed for an acoustic group.
func (m *HubManager) GroupGeneration(groupID string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	group := m.groups[groupID]
	if group == nil {
		return 0
	}
	m.expireLeaseLocked(group, m.now())
	return group.generation
}

func (m *HubManager) expireLeaseLocked(group *acousticGroup, now time.Time) {
	if group.lease.id != "" && !group.lease.active(now) {
		delete(m.leases, group.lease.id)
		group.lease = wakeLease{}
		group.generation++
	}
}

func (m *HubManager) ReleaseLease(leaseID string)          { m.releaseByID(leaseID, true) }
func (m *HubManager) ReleaseLeaseImmediate(leaseID string) { m.releaseByID(leaseID, false) }

func (m *HubManager) releaseByID(leaseID string, applyCooldown bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if group := m.leases[leaseID]; group != nil {
		now := m.now()
		if group.lease.active(now) {
			m.releaseLease(group, now, applyCooldown)
		} else {
			m.expireLeaseLocked(group, now)
		}
	}
}

func (m *HubManager) releaseLease(group *acousticGroup, now time.Time, applyCooldown bool) {
	if group.lease.id != "" {
		delete(m.leases, group.lease.id)
		group.lease = wakeLease{}
		group.generation++
	}
	if applyCooldown {
		group.cooldownUntil = now.Add(group.cooldown)
	} else {
		group.cooldownUntil = time.Time{}
	}

}
func (m *HubManager) SetNodeOnline(nodeID string, online bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.byID[nodeID]
	if n == nil || n.online == online {
		return
	}
	n.online = online
	group := n.group
	if group == nil {
		return
	}
	if online {
		group.onlineNodes++
		return
	}
	group.onlineNodes--
	now := m.now()
	if group.lease.node == n && group.lease.active(now) {
		m.releaseLease(group, now, true)

	}
	if b := group.ballot; b != nil {
		for i, c := range b.claims {
			if c.node == n {
				b.remove(i)
			}
		}
		m.closeReadyBallot(group, b, now)
	}
}

// DisconnectNode prevents further wake awards and relinquishes the node's active lease.
func (m *HubManager) DisconnectNode(nodeID string) {
	m.SetNodeOnline(nodeID, false)
}
