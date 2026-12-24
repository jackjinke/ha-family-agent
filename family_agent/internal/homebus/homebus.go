package homebus

import (
	"context"
	"time"
)

type EntityState struct {
	EntityID    string         `json:"entity_id"`
	State       string         `json:"state"`
	AreaID      string         `json:"area_id"`
	Attributes  map[string]any `json:"attributes"`
	LastChanged time.Time      `json:"last_changed"`
}

type ServiceCall struct {
	Domain    string
	Service   string
	EntityIDs []string
	Data      map[string]any
}

type HistoryPoint struct {
	State       string    `json:"state"`
	LastChanged time.Time `json:"last_changed"`
}

type Event struct {
	EventType      string
	EntityID       string
	OldState       string
	NewState       string
	Data           map[string]any
	ReceivedAt     time.Time
	StateChangedAt time.Time // Home Assistant's new_state.last_changed, not receipt time.
}

// Bus connects the hub to Home Assistant. CallService expects a call already
// authorized by HAGuard against the declarative household policy.
type Bus interface {
	GetState(ctx context.Context, entityID string) (EntityState, bool, error)
	ListStates(ctx context.Context) ([]EntityState, error)
	EntitiesInArea(ctx context.Context, areaID string) ([]EntityState, error)
	CallService(ctx context.Context, call ServiceCall) error
	Notify(ctx context.Context, service, title, message string) error
	SubscribeEvents(ctx context.Context) (<-chan Event, error)
}

