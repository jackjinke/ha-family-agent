package homebus

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"
)

// ErrVolumeAttenuationUnsupported means an announcement was not played because
// the adapter could not guarantee the requested attenuation.
var ErrVolumeAttenuationUnsupported = errors.New("Assist satellite announcement does not support volume attenuation")

const familyAgent = "ha_family_agent"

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

type PipelineInfo struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	ConversationEngine string `json:"conversation_engine"`
	PreferLocalIntents bool   `json:"prefer_local_intents"`
}

type PipelineSafetyReport struct {
	Healthy               bool
	Pipelines             []PipelineInfo
	ExposedDeniedEntities []string
	Warnings              []string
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
// authorized by the guard; IsExposed checks explicit exposure to Assist.
type Bus interface {
	GetState(ctx context.Context, entityID string) (EntityState, bool, error)
	ListStates(ctx context.Context) ([]EntityState, error)
	EntitiesInArea(ctx context.Context, areaID string) ([]EntityState, error)
	IsExposed(ctx context.Context, entityID string) (bool, error)
	CallService(ctx context.Context, call ServiceCall) error
	Announce(ctx context.Context, assistEntityID, message string, volumePct int) error
	Notify(ctx context.Context, service, title, message string) error
	CheckPipelineSafety(ctx context.Context, deniedDomains []string) (PipelineSafetyReport, error)
	SubscribeEvents(ctx context.Context) (<-chan Event, error)
}

func isFamilyAgent(engine string) bool {
	return engine == familyAgent || engine == "conversation."+familyAgent
}

func pipelineSafetyReport(pipelines []PipelineInfo, deniedDomains []string, isBound func(string) bool, exposed iter.Seq[string]) PipelineSafetyReport {
	report := PipelineSafetyReport{Pipelines: pipelines}
	for _, pipeline := range pipelines {
		if pipeline.PreferLocalIntents && isBound(pipeline.ConversationEngine) {
			report.Warnings = append(report.Warnings, fmt.Sprintf("Assist pipeline %q (%s) uses %s with prefer_local_intents enabled", pipeline.Name, pipeline.ID, familyAgent))
		}
	}
	if len(deniedDomains) != 0 {
		for entityID := range exposed {
			domain, _, ok := strings.Cut(entityID, ".")
			if ok && slices.Contains(deniedDomains, domain) {
				report.ExposedDeniedEntities = append(report.ExposedDeniedEntities, entityID)
			}
		}
	}
	slices.Sort(report.ExposedDeniedEntities)
	for _, entityID := range report.ExposedDeniedEntities {
		report.Warnings = append(report.Warnings, fmt.Sprintf("Assist exposes denied entity %q", entityID))
	}
	report.Healthy = len(report.Warnings) == 0
	return report
}
