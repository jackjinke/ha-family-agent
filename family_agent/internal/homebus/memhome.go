package homebus

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

var _ Bus = (*MemHome)(nil)

// Announcement records a request to speak on an Assist satellite.
type Announcement struct {
	AssistEntityID string
	Message        string
	VolumePct      int
}

// Notification records a request to a Home Assistant notify service.
type Notification struct {
	Service string
	Title   string
	Message string
}

type memEntity struct {
	state   EntityState
	exposed bool
}

type memSubscription struct {
	ctx     context.Context
	pending []Event
	wake    chan struct{}
}

// MemHome is a mutable Home Assistant simulation for offline scenarios.
// Its zero value is ready to use.
type MemHome struct {
	mu            sync.RWMutex
	entities      map[string]memEntity
	pipelines     []PipelineInfo
	serviceHook   func(context.Context, ServiceCall) error
	calls         []ServiceCall
	announcements []Announcement
	notifications []Notification
	subs          map[*memSubscription]struct{}
	snapshot      *HomeSnapshot
}

func NewMemHome() *MemHome { return &MemHome{} }

// SetEntity changes the fixture without emitting an event. Use EmitEvent to
// inject an external event; simulated service state changes emit events themselves.
func (m *MemHome) SetEntity(state EntityState, exposed bool) {
	state.Attributes = cloneData(state.Attributes)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entities == nil {
		m.entities = make(map[string]memEntity)
	}
	m.entities[state.EntityID] = memEntity{state: state, exposed: exposed}
}

func (m *MemHome) SetPipelines(pipelines []PipelineInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pipelines = slices.Clone(pipelines)
}

// SetSnapshot configures a static HomeSnapshot returned by HomeSnapshot in offline tests.
func (m *MemHome) SetSnapshot(snap *HomeSnapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snapshot = snap
}

// HomeSnapshot returns the configured test snapshot, if any.
func (m *MemHome) HomeSnapshot(_ context.Context, _ time.Duration) (*HomeSnapshot, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.snapshot, nil
}

// SetServiceHook changes the hook for subsequent CallService attempts. Hooks
// run outside the fixture lock and should honor ctx to stop their own work.
func (m *MemHome) SetServiceHook(hook func(ctx context.Context, call ServiceCall) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.serviceHook = hook
}

func (m *MemHome) GetState(ctx context.Context, entityID string) (EntityState, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return EntityState{}, false, err
	}
	entity, ok := m.entities[entityID]
	state := entity.state
	state.Attributes = cloneData(state.Attributes)
	return state, ok, nil
}

func (m *MemHome) ListStates(ctx context.Context) ([]EntityState, error) {
	return m.listStates(ctx, "", false)
}

func (m *MemHome) EntitiesInArea(ctx context.Context, areaID string) ([]EntityState, error) {
	if areaID == "" {
		return m.listStates(ctx, "", false)
	}
	return m.listStates(ctx, areaID, true)
}

func (m *MemHome) listStates(ctx context.Context, areaID string, filterArea bool) ([]EntityState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var states []EntityState
	if !filterArea && len(m.entities) != 0 {
		states = make([]EntityState, 0, len(m.entities))
	}
	for _, entity := range m.entities {
		state := entity.state
		if !filterArea || state.AreaID == areaID {
			state.Attributes = cloneData(state.Attributes)
			states = append(states, state)
		}
	}
	slices.SortFunc(states, func(a, b EntityState) int { return strings.Compare(a.EntityID, b.EntityID) })
	return states, nil
}

func (m *MemHome) IsExposed(ctx context.Context, entityID string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return m.entities[entityID].exposed, nil
}

func (m *MemHome) CallService(ctx context.Context, call ServiceCall) error {
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return err
	}
	call = cloneServiceCall(call)
	m.calls = append(m.calls, call)
	hook := m.serviceHook
	m.mu.Unlock()

	if hook != nil {
		if err := runServiceHook(ctx, hook, cloneServiceCall(call)); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	m.applyService(call)
	return nil
}

func runServiceHook(ctx context.Context, hook func(context.Context, ServiceCall) error, call ServiceCall) error {
	if ctx.Done() == nil {
		return hook(ctx, call)
	}
	result := make(chan error, 1)
	go func() { result <- hook(ctx, call) }()
	select {
	case err := <-result:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *MemHome) applyService(call ServiceCall) {
	var newState string
	var toggled map[string]struct{}
	switch call.Service {
	case "turn_on":
		newState = "on"
	case "turn_off":
		newState = "off"
	case "toggle":
		if len(call.EntityIDs) > 1 {
			toggled = make(map[string]struct{}, len(call.EntityIDs))
		}
	default:
		return
	}
	var changedAt time.Time
	for _, entityID := range call.EntityIDs {
		entity, ok := m.entities[entityID]
		if !ok || (call.Domain != "homeassistant" && !strings.HasPrefix(entityID, call.Domain+".")) {
			continue
		}
		oldState := entity.state.State
		if call.Service == "toggle" {
			if toggled != nil {
				if _, seen := toggled[entityID]; seen {
					continue
				}
				toggled[entityID] = struct{}{}
			}
			newState = "on"
			if oldState == "on" {
				newState = "off"
			}
		}
		if oldState == newState {
			continue
		}
		if changedAt.IsZero() {
			changedAt = time.Now().UTC()
		}
		entity.state.State = newState
		entity.state.LastChanged = changedAt
		m.entities[entityID] = entity
		m.enqueueEvent(Event{
			EventType: "state_changed", EntityID: entityID, OldState: oldState,
			NewState: newState, ReceivedAt: changedAt, StateChangedAt: changedAt,
		})
	}
}

func (m *MemHome) Announce(ctx context.Context, assistEntityID, message string, volumePct int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	m.announcements = append(m.announcements, Announcement{
		AssistEntityID: assistEntityID, Message: message, VolumePct: volumePct,
	})
	return nil
}

func (m *MemHome) Notify(ctx context.Context, service, title, message string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	m.notifications = append(m.notifications, Notification{
		Service: notifyServiceName(service), Title: title, Message: message,
	})
	return nil
}

// RecordedCalls returns attempted CallService requests, including hook failures.
func (m *MemHome) RecordedCalls() []ServiceCall {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.calls) == 0 {
		return nil
	}
	calls := make([]ServiceCall, len(m.calls))
	for i, call := range m.calls {
		calls[i] = cloneServiceCall(call)
	}
	return calls
}

func (m *MemHome) RecordedAnnouncements() []Announcement {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Clone(m.announcements)
}

func (m *MemHome) RecordedNotifications() []Notification {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Clone(m.notifications)
}

func (m *MemHome) CheckPipelineSafety(ctx context.Context, deniedDomains []string) (PipelineSafetyReport, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return PipelineSafetyReport{}, err
	}
	report := pipelineSafetyReport(slices.Clone(m.pipelines), deniedDomains, isFamilyAgent, func(yield func(string) bool) {
		for entityID, entity := range m.entities {
			if entity.exposed && !yield(entityID) {
				return
			}
		}
	})
	return report, nil
}

func (m *MemHome) EmitEvent(ev Event) {
	if ev.ReceivedAt.IsZero() {
		ev.ReceivedAt = time.Now().UTC()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enqueueEvent(ev)
}

// Queue separately for each subscriber so a slow reader does not block service
// calls or other subscribers, and each reader owns its delivered event data.
func (m *MemHome) enqueueEvent(ev Event) {
	for sub := range m.subs {
		if sub.ctx.Err() != nil {
			continue
		}
		copy := ev
		copy.Data = cloneData(ev.Data)
		sub.pending = append(sub.pending, copy)
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}

func (m *MemHome) SubscribeEvents(ctx context.Context) (<-chan Event, error) {
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if m.subs == nil {
		m.subs = make(map[*memSubscription]struct{})
	}
	sub := &memSubscription{ctx: ctx, wake: make(chan struct{}, 1)}
	m.subs[sub] = struct{}{}
	m.mu.Unlock()

	out := make(chan Event)
	go func() {
		defer close(out)
		defer func() {
			m.mu.Lock()
			delete(m.subs, sub)
			m.mu.Unlock()
		}()
		for ctx.Err() == nil {
			m.mu.Lock()
			if len(sub.pending) == 0 {
				m.mu.Unlock()
				select {
				case <-sub.wake:
					continue
				case <-ctx.Done():
					return
				}
			}
			event := sub.pending[0]
			sub.pending[0] = Event{}
			sub.pending = sub.pending[1:]
			if len(sub.pending) == 0 {
				sub.pending = nil
			}
			m.mu.Unlock()
			select {
			case out <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

func cloneServiceCall(call ServiceCall) ServiceCall {
	call.EntityIDs = slices.Clone(call.EntityIDs)
	call.Data = cloneData(call.Data)
	return call
}

func cloneData(data map[string]any) map[string]any {
	out := maps.Clone(data)
	for key, value := range out {
		out[key] = cloneValue(value)
	}
	return out
}

func cloneValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return cloneData(value)
	case []any:
		out := slices.Clone(value)
		for i, item := range out {
			out[i] = cloneValue(item)
		}
		return out
	case []string:
		return slices.Clone(value)
	case []byte:
		return slices.Clone(value)
	case map[string]string:
		return maps.Clone(value)
	default:
		return value
	}
}
