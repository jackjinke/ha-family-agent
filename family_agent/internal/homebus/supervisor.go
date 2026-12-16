package homebus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/gorilla/websocket"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultSupervisorURL = "http://supervisor/core"
	wsRequestTimeout     = 15 * time.Second
	serviceCallTimeout   = 12 * time.Second
)

var _ Bus = (*SupervisorBus)(nil)

// SupervisorBus uses HA's Core REST and WebSocket interfaces through Supervisor.
// A direct Core base URL can also be used with a Core access token.
type SupervisorBus struct {
	baseURL    string
	token      string
	httpClient *http.Client
	wsDialer   websocket.Dialer
	snapCache  snapshotCache
}

func NewSupervisorBus(baseURL, token string, httpClient *http.Client) *SupervisorBus {
	if baseURL == "" {
		baseURL = defaultSupervisorURL
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	wsDialer := *websocket.DefaultDialer
	wsDialer.HandshakeTimeout = wsRequestTimeout
	if transport, ok := httpClient.Transport.(*http.Transport); ok && transport != nil {
		wsDialer.Proxy = transport.Proxy
		wsDialer.NetDialContext = transport.DialContext
		wsDialer.NetDialTLSContext = transport.DialTLSContext
		wsDialer.TLSClientConfig = transport.TLSClientConfig
	}
	return &SupervisorBus{
		baseURL: strings.TrimRight(baseURL, "/"), token: token,
		httpClient: httpClient, wsDialer: wsDialer,
	}
}

func (b *SupervisorBus) GetState(ctx context.Context, entityID string) (EntityState, bool, error) {
	var state EntityState
	status, err := b.rest(ctx, http.MethodGet, "/states/"+url.PathEscape(entityID), nil, &state)
	if status == http.StatusNotFound {
		return EntityState{}, false, nil
	}
	if err != nil {
		return EntityState{}, false, err
	}
	return state, true, nil
}

func (b *SupervisorBus) ListStates(ctx context.Context) ([]EntityState, error) {
	var states []EntityState
	if _, err := b.rest(ctx, http.MethodGet, "/states", nil, &states); err != nil {
		return nil, err
	}
	return states, nil
}

func (b *SupervisorBus) CallService(ctx context.Context, call ServiceCall) error {
	if !validSlug(call.Domain) || !validSlug(call.Service) {
		return fmt.Errorf("invalid Home Assistant service %q.%q", call.Domain, call.Service)
	}
	data := call.Data
	if len(call.EntityIDs) != 0 {
		data = maps.Clone(data)
		if data == nil {
			data = make(map[string]any, 1)
		}
		data["entity_id"] = call.EntityIDs
	}
	if data == nil {
		data = map[string]any{}
	}
	callCtx, cancel := context.WithTimeout(ctx, serviceCallTimeout)
	defer cancel()
	_, err := b.rest(callCtx, http.MethodPost, "/services/"+call.Domain+"/"+call.Service, data, nil)
	return err
}

func (b *SupervisorBus) Announce(ctx context.Context, assistEntityID, message string, volumePct int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if volumePct > 0 && volumePct < 100 {
		// Core has no per-announcement volume field. Do not play at an unknown
		// volume when the scheduler requested attenuation.
		return ErrVolumeAttenuationUnsupported
	}
	objectID, ok := strings.CutPrefix(assistEntityID, "assist_satellite.")
	if !ok || !validSlug(objectID) {
		return fmt.Errorf("invalid Assist satellite entity ID %q", assistEntityID)
	}
	return b.CallService(ctx, ServiceCall{
		Domain: "assist_satellite", Service: "announce", EntityIDs: []string{assistEntityID},
		Data: map[string]any{"message": message},
	})
}

func (b *SupervisorBus) Notify(ctx context.Context, service, title, message string) error {
	return b.CallService(ctx, ServiceCall{
		Domain: "notify", Service: notifyServiceName(service),
		Data: map[string]any{"title": title, "message": message},
	})
}

func notifyServiceName(service string) string {
	return strings.TrimPrefix(service, "notify.")
}

func validSlug(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '_' {
			return false
		}
	}
	return true
}

func (b *SupervisorBus) rest(ctx context.Context, method, path string, data map[string]any, result any) (int, error) {
	var body io.Reader
	if data != nil {
		encoded, err := json.Marshal(data)
		if err != nil {
			return 0, fmt.Errorf("encode HA %s %s: %w", method, path, err)
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.baseURL+"/api"+path, body)
	if err != nil {
		return 0, fmt.Errorf("create HA %s %s request: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("send HA %s %s request: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		msg := strings.TrimSpace(string(errBody))
		if msg != "" {
			return resp.StatusCode, fmt.Errorf("HA %s %s returned HTTP %d: %s", method, path, resp.StatusCode, msg)
		}
		return resp.StatusCode, fmt.Errorf("HA %s %s returned HTTP %d", method, path, resp.StatusCode)
	}
	if result != nil {
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
			return resp.StatusCode, fmt.Errorf("decode HA %s %s response: %w", method, path, err)
		}
	} else if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return resp.StatusCode, fmt.Errorf("read HA %s %s response: %w", method, path, err)
	}
	return resp.StatusCode, nil
}

type entityRegistryEntry struct {
	EntityID string `json:"entity_id"`
	DeviceID string `json:"device_id"`
	AreaID   string `json:"area_id"`
	Platform string `json:"platform"`
}

func (b *SupervisorBus) EntitiesInArea(ctx context.Context, areaQuery string) ([]EntityState, error) {
	socket, err := b.openSocket(ctx)
	if err != nil {
		return nil, err
	}
	defer socket.close()

	targetAreaID := strings.TrimSpace(areaQuery)
	if targetAreaID != "" {
		var areas []struct {
			AreaID  string   `json:"area_id"`
			Name    string   `json:"name"`
			Aliases []string `json:"aliases"`
		}
		if err := socket.request("config/area_registry/list", "", &areas); err == nil {
			for _, area := range areas {
				if area.AreaID == targetAreaID || strings.EqualFold(area.Name, targetAreaID) {
					targetAreaID = area.AreaID
					break
				}
				for _, alias := range area.Aliases {
					if strings.EqualFold(alias, targetAreaID) {
						targetAreaID = area.AreaID
						break
					}
				}
			}
		}
	}

	var entities []entityRegistryEntry
	if err := socket.request("config/entity_registry/list", "", &entities); err != nil {
		return nil, err
	}
	var devices []struct {
		ID     string `json:"id"`
		AreaID string `json:"area_id"`
	}
	if err := socket.request("config/device_registry/list", "", &devices); err != nil {
		return nil, err
	}
	deviceAreas := make(map[string]string, len(devices))
	for _, device := range devices {
		if device.AreaID != "" {
			deviceAreas[device.ID] = device.AreaID
		}
	}
	entityAreas := make(map[string]string, len(entities))
	for _, entity := range entities {
		area := entity.AreaID
		if area == "" && entity.DeviceID != "" {
			area = deviceAreas[entity.DeviceID]
		}
		if area != "" {
			entityAreas[entity.EntityID] = area
		}
	}
	states, err := b.ListStates(ctx)
	if err != nil {
		return nil, err
	}
	var out []EntityState
	for _, state := range states {
		area := entityAreas[state.EntityID]
		if targetAreaID != "" && area != targetAreaID {
			continue
		}
		state.AreaID = area
		out = append(out, state)
	}
	return out, nil
}

func (b *SupervisorBus) ExposedEntities(ctx context.Context) (map[string]bool, error) {
	socket, err := b.openSocket(ctx)
	if err != nil {
		return nil, err
	}
	defer socket.close()
	exposed, err := socket.exposedEntities()
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(exposed))
	for id, entry := range exposed {
		if entry.Conversation {
			out[id] = true
		}
	}
	return out, nil
}

type exposureList map[string]struct {
	Conversation bool `json:"conversation"`
}

func (s *haSocket) exposedEntities() (exposureList, error) {
	var result struct {
		Entities exposureList `json:"exposed_entities"`
	}
	if err := s.request("homeassistant/expose_entity/list", "", &result); err != nil {
		return nil, err
	}
	if result.Entities == nil {
		return nil, fmt.Errorf("HA exposure response is missing exposed_entities")
	}
	return result.Entities, nil
}

func (b *SupervisorBus) IsExposed(ctx context.Context, entityID string) (bool, error) {
	socket, err := b.openSocket(ctx)
	if err != nil {
		return false, err
	}
	defer socket.close()
	exposed, err := socket.exposedEntities()
	if err != nil {
		return false, err
	}
	return exposed[entityID].Conversation, nil
}

func (b *SupervisorBus) CheckPipelineSafety(ctx context.Context, deniedDomains []string) (PipelineSafetyReport, error) {
	socket, err := b.openSocket(ctx)
	if err != nil {
		return PipelineSafetyReport{}, err
	}
	defer socket.close()

	var result struct {
		Pipelines []PipelineInfo `json:"pipelines"`
	}
	if err := socket.request("assist_pipeline/pipeline/list", "", &result); err != nil {
		return PipelineSafetyReport{}, err
	}
	if result.Pipelines == nil {
		return PipelineSafetyReport{}, fmt.Errorf("HA pipeline response is missing pipelines")
	}
	exposed, err := socket.exposedEntities()
	if err != nil {
		return PipelineSafetyReport{}, err
	}

	// HA stores conversation engine entity IDs, which users can rename. Only
	// engines with local intents enabled need a registry lookup to identify them.
	var familyEntities map[string]struct{}
	for _, pipeline := range result.Pipelines {
		engine := pipeline.ConversationEngine
		if pipeline.PreferLocalIntents && strings.HasPrefix(engine, "conversation.") && !isFamilyAgent(engine) && engine != "conversation.home_assistant" {
			var entities []entityRegistryEntry
			if err := socket.request("config/entity_registry/list", "", &entities); err != nil {
				return PipelineSafetyReport{}, err
			}
			familyEntities = make(map[string]struct{})
			for _, entity := range entities {
				if entity.Platform == familyAgent {
					familyEntities[entity.EntityID] = struct{}{}
				}
			}
			break
		}
	}
	return pipelineSafetyReport(result.Pipelines, deniedDomains, func(engine string) bool {
		_, registered := familyEntities[engine]
		return registered || isFamilyAgent(engine)
	}, func(yield func(string) bool) {
		for entityID, settings := range exposed {
			if settings.Conversation && !yield(entityID) {
				return
			}
		}
	}), nil
}

func (b *SupervisorBus) SubscribeEvents(ctx context.Context) (<-chan Event, error) {
	socket, err := b.openSocket(ctx)
	if err != nil {
		return nil, err
	}
	if err := socket.request("subscribe_events", "state_changed", nil); err != nil {
		socket.close()
		return nil, err
	}
	if err := socket.conn.SetReadDeadline(time.Time{}); err != nil {
		socket.close()
		return nil, fmt.Errorf("start HA event stream: %w", socket.contextError(err))
	}

	events := make(chan Event)
	go func() {
		defer close(events)
		defer socket.close()
		for ctx.Err() == nil {
			var message struct {
				ID    int    `json:"id"`
				Type  string `json:"type"`
				Event struct {
					Type string         `json:"event_type"`
					Data map[string]any `json:"data"`
				} `json:"event"`
			}
			if err := socket.conn.ReadJSON(&message); err != nil {
				return
			}
			if message.Type != "event" || message.ID != socket.id || message.Event.Type != "state_changed" {
				continue
			}
			data := message.Event.Data
			entityID, _ := data["entity_id"].(string)
			if entityID == "" {
				continue
			}
			newState, _ := data["new_state"].(map[string]any)
			changedAt, _ := newState["last_changed"].(string)
			changed, _ := time.Parse(time.RFC3339Nano, changedAt)
			event := Event{
				EventType: message.Event.Type, EntityID: entityID,
				OldState: stateValue(data["old_state"]), NewState: stateValue(newState),
				Data: data, ReceivedAt: time.Now().UTC(), StateChangedAt: changed,
			}
			select {
			case events <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	return events, nil
}

func stateValue(value any) string {
	state, _ := value.(map[string]any)
	text, _ := state["state"].(string)
	return text
}

// Each socket belongs to one operation (or subscriber), so its RPC IDs and
// reads are not shared across callers.
type haSocket struct {
	conn *websocket.Conn
	ctx  context.Context
	stop func() bool
	id   int
}

func (b *SupervisorBus) openSocket(ctx context.Context) (*haSocket, error) {
	endpoint, err := url.Parse(b.baseURL + "/api/websocket")
	if err != nil {
		return nil, fmt.Errorf("parse HA WebSocket URL: %w", err)
	}
	switch endpoint.Scheme {
	case "http":
		endpoint.Scheme = "ws"
	case "https":
		endpoint.Scheme = "wss"
	default:
		return nil, fmt.Errorf("unsupported HA URL scheme %q", endpoint.Scheme)
	}
	conn, _, err := b.wsDialer.DialContext(ctx, endpoint.String(), nil)
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("connect HA WebSocket: %w", err)
	}
	s := &haSocket{conn: conn, ctx: ctx}
	s.stop = context.AfterFunc(ctx, func() { _ = conn.Close() })
	if err := s.authenticate(b.token); err != nil {
		s.close()
		return nil, fmt.Errorf("authenticate HA WebSocket: %w", s.contextError(err))
	}
	return s, nil
}

func (s *haSocket) close() {
	s.stop()
	_ = s.conn.Close()
}

func (s *haSocket) contextError(err error) error {
	if ctxErr := s.ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

func (s *haSocket) setRequestDeadline() error {
	deadline := time.Now().Add(wsRequestTimeout)
	if err := s.conn.SetReadDeadline(deadline); err != nil {
		return err
	}
	return s.conn.SetWriteDeadline(deadline)
}

func (s *haSocket) authenticate(token string) error {
	if err := s.setRequestDeadline(); err != nil {
		return err
	}
	var response struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := s.conn.ReadJSON(&response); err != nil {
		return err
	}
	if response.Type != "auth_required" {
		return fmt.Errorf("expected auth_required, got %q", response.Type)
	}
	if err := s.conn.WriteJSON(map[string]string{"type": "auth", "access_token": token}); err != nil {
		return err
	}
	response.Message = ""
	if err := s.conn.ReadJSON(&response); err != nil {
		return err
	}
	if response.Type != "auth_ok" {
		return fmt.Errorf("expected auth_ok, got %q: %s", response.Type, response.Message)
	}
	return nil
}

func (s *haSocket) request(command, eventType string, result any) error {
	if err := s.setRequestDeadline(); err != nil {
		return fmt.Errorf("set deadline for HA %s: %w", command, s.contextError(err))
	}
	s.id++
	message := struct {
		ID        int    `json:"id"`
		Type      string `json:"type"`
		EventType string `json:"event_type,omitempty"`
	}{s.id, command, eventType}
	if err := s.conn.WriteJSON(message); err != nil {
		return fmt.Errorf("send HA %s: %w", command, s.contextError(err))
	}
	for {
		var response struct {
			ID      int             `json:"id"`
			Type    string          `json:"type"`
			Success bool            `json:"success"`
			Result  json.RawMessage `json:"result"`
			Error   struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := s.conn.ReadJSON(&response); err != nil {
			return fmt.Errorf("read HA %s: %w", command, s.contextError(err))
		}
		if response.Type != "result" || response.ID != s.id {
			continue
		}
		if !response.Success {
			return fmt.Errorf("HA %s failed (%s): %s", command, response.Error.Code, response.Error.Message)
		}
		if result != nil {
			if err := json.Unmarshal(response.Result, result); err != nil {
				return fmt.Errorf("decode HA %s result: %w", command, err)
			}
		}
		return nil
	}
}
