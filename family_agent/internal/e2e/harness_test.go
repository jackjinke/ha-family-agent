// Package e2e exercises the production hub offline, with fakes at its egress seams.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/brain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/memory"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/node"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/scheduler"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/tools"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/transport/habridge"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/web"
)

const (
	sofa        = "node_living_sofa"
	dining      = "node_living_dining"
	study       = "node_study"
	kids        = "node_kids_room"
	adult       = "adult_1"
	otherAdult  = "adult_2"
	senior      = "senior_1"
	child       = "child_1"
	bridgeToken = "test-secret-token"
)

var exampleFiles = [4]string{
	"../../examples/hub.example.yaml", "../../examples/nodes.example.yaml",
	"../../examples/members.example.yaml", "../../examples/ha-policy.example.yaml",
}

func loadExamples(t *testing.T) *config.Bundle {
	t.Helper()
	cfg, err := config.LoadFromFiles(exampleFiles[0], exampleFiles[1], exampleFiles[2], exampleFiles[3])
	must(t, err)
	return cfg
}

type hubOptions struct {
	configure func(*config.Bundle)
	rounds    []llm.ScriptedRound
	curation  []string
	bridge    func(*habridge.Deps)
}

// homeFixture keeps the egress fake intact except for scenario-specific latency,
// subscription readiness, and an injected lack of volume control.
type homeFixture struct {
	*homebus.MemHome
	beforeGetState func(context.Context, string) error
	subscribed     chan struct{}
	noAttenuation  bool
}

func (f *homeFixture) GetState(ctx context.Context, id string) (homebus.EntityState, bool, error) {
	if f.beforeGetState != nil {
		if err := f.beforeGetState(ctx, id); err != nil {
			return homebus.EntityState{}, false, err
		}
	}
	return f.MemHome.GetState(ctx, id)
}

func (f *homeFixture) Announce(ctx context.Context, entity, text string, volume int) error {
	if f.noAttenuation && volume < 100 {
		return homebus.ErrVolumeAttenuationUnsupported
	}
	return f.MemHome.Announce(ctx, entity, text, volume)
}

func (f *homeFixture) SubscribeEvents(ctx context.Context) (<-chan homebus.Event, error) {
	events, err := f.MemHome.SubscribeEvents(ctx)
	if err == nil && f.subscribed != nil {
		select {
		case f.subscribed <- struct{}{}:
		case <-ctx.Done():
		}
	}
	return events, err
}

type testHub struct {
	ctx       context.Context
	cfg       *config.Bundle
	db        *store.DB
	dbPath    string
	home      *homeFixture
	model     *llm.FakeClient
	voice     *speech.FakeProvider
	identity  *identity.StoreResolver
	nodes     *node.HubManager
	memory    *memory.SQLiteStore
	scheduler *scheduler.SQLiteEngine
	guard     *tools.HAGuard
	registry  *tools.DefaultRegistry
	brain     *brain.TurnEngine
	bridge    *habridge.Server
	tz        *time.Location
}

func newTestHub(t *testing.T, opts ...hubOptions) *testHub {
	t.Helper()
	cfg := loadExamples(t)
	for i := range cfg.Members.Members {
		m := &cfg.Members.Members[i]
		m.HAUserID = haUser(m.MemberID)
	}
	var rounds []llm.ScriptedRound
	var curation []string
	for _, opt := range opts {
		if opt.configure != nil {
			opt.configure(cfg)
		}
		rounds = append(rounds, opt.rounds...)
		curation = append(curation, opt.curation...)
	}
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "family_agent.db")
	db, err := store.Open(path)
	must(t, err)
	t.Cleanup(func() { closeFixture(t, db) })
	tz, err := time.LoadLocation(cfg.Hub.Household.Timezone)
	must(t, err)
	h := &testHub{
		ctx: ctx, cfg: cfg, db: db, dbPath: path, tz: tz,
		home:  &homeFixture{MemHome: homebus.NewMemHome()},
		model: llm.NewFakeClient(rounds, curation),
		voice: speech.NewFakeProvider(cfg.Hub.Speech.Placeholder.Phrases),
	}
	h.identity = identity.NewStoreResolver(db, cfg.Members)
	must(t, h.identity.SeedFromConfig(ctx))
	h.nodes = node.NewHubManager(db, h.home, cfg.Nodes, tz)
	must(t, h.nodes.SeedFromConfig(ctx))
	h.memory = memory.NewSQLiteStore(db, h.model, cfg.Hub.Memory)
	t.Cleanup(func() { closeFixture(t, h.memory) })
	h.scheduler = scheduler.NewSQLiteEngine(db, h.nodes, h.home, h.voice, tz)
	h.guard, err = tools.NewHAGuard(cfg.HAPolicy, h.home)
	must(t, err)
	h.registry = tools.NewDefaultRegistry(db, h.guard, h.home, h.memory, h.scheduler, tz, nil)
	h.brain = brain.NewTurnEngine(db, h.memory, h.registry, h.model, h.voice, cfg.Hub, tz)
	deps := habridge.Deps{
		DB: db, Nodes: h.nodes, Identity: h.identity, Memory: h.memory,
		Scheduler: h.scheduler, Brain: h.brain, Speech: h.voice, Bus: h.home,
		DeniedDomains: h.guard.DeniedDomains(), APIToken: bridgeToken, IngressUI: web.NewHandler(),
		IsTrustedIngressPeer: func(string) bool { return false },
	}
	for _, opt := range opts {
		if opt.bridge != nil {
			opt.bridge(&deps)
		}
	}
	h.bridge = habridge.NewServer(deps)
	h.entity("light.living_main", "living_room", "off", true)
	h.entity("light.study_main", "study", "off", true)
	h.entity("light.kids_main", "kids_room", "off", true)
	h.entity("climate.living_main", "living_room", "cool", true)
	h.entity("fan.kids_main", "kids_room", "off", true)
	return h
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func closeFixture(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Error(err)
	}
}

func haUser(member string) string {
	if member == "" {
		return ""
	}
	return "ha-" + member
}

func (h *testHub) entity(id, area, state string, exposed bool) {
	h.home.SetEntity(homebus.EntityState{EntityID: id, AreaID: area, State: state}, exposed)
}

func (h *testHub) actor(t *testing.T, nodeID, member, turnID string) (domain.NodeProfile, domain.SpeakerContext) {
	t.Helper()
	profile, ok := h.nodes.Profile(nodeID)
	if !ok {
		t.Fatalf("unknown test node %q", nodeID)
	}
	speaker := h.identity.Resolve(h.ctx, identity.IdentityInput{Node: profile, HAUserID: haUser(member), TurnID: turnID})
	if member != "" && (speaker.Kind != domain.IdentityIdentified || speaker.MemberID != member) {
		t.Fatalf("authenticated fixture %q resolved to %+v", member, speaker)
	}
	return profile, speaker
}

func (h *testHub) directInput(t *testing.T, nodeID, member, transcript, continuationID string) brain.TurnInput {
	t.Helper()
	profile, speaker := h.actor(t, nodeID, member, "")
	return brain.TurnInput{
		Node: profile, Speaker: speaker, Transcript: transcript, TransportMode: "direct_ws",
		HubConversationID: continuationID, ContinuationVerified: continuationID != "",
	}
}

func (h *testHub) run(t *testing.T, in brain.TurnInput) turnResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, 2*time.Second)
	defer cancel()
	result := collectTurn(t, ctx, h.brain.RunTurn(ctx, in))
	if result.audit.GenerationStatus != brain.GenSucceeded || result.err != nil {
		t.Fatalf("turn %q: audit %+v, error %v", in.Transcript, result.audit, result.err)
	}
	return result
}

type turnResult struct {
	audit  brain.TurnAudit
	events []brain.TurnEvent
	err    error
}

func collectTurn(t *testing.T, ctx context.Context, events <-chan brain.TurnEvent) turnResult {
	t.Helper()
	var r turnResult
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				if r.audit.TurnID == "" || r.audit.HubConversationID == "" {
					t.Fatalf("missing terminal turn audit: %+v", r.events)
				}
				return r
			}
			r.events = append(r.events, ev)
			if ev.Kind == brain.EventError {
				r.err = ev.Err
			}
			if ev.Kind == brain.EventGenerationDone && ev.Audit != nil {
				r.audit = *ev.Audit
			}
		case <-ctx.Done():
			t.Fatalf("waiting for turn events: %v", ctx.Err())
		}
	}
}

func (r turnResult) eventsOf(kind brain.TurnEventKind) []brain.TurnEvent {
	var out []brain.TurnEvent
	for _, ev := range r.events {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func (r turnResult) continued(t *testing.T, want bool) {
	t.Helper()
	events := r.eventsOf(brain.EventContinueConversation)
	if len(events) != 1 || events[0].Continue != want {
		t.Fatalf("continue_conversation = %+v, want one %t", events, want)
	}
}

func textRound(text string) llm.ScriptedRound {
	return llm.ScriptedRound{TextDeltas: []string{text}}
}

func callItem(id, tool, args string) llm.ResponseItem {
	return llm.ResponseItem{Type: "function_call", CallID: id, Name: tool, Arguments: args}
}

func toolRound(items ...llm.ResponseItem) llm.ScriptedRound {
	return llm.ScriptedRound{OutputItems: items}
}

func (h *testHub) assemble(t *testing.T, nodeID, member, conversation, query string) memory.MemoryPacket {
	t.Helper()
	profile, speaker := h.actor(t, nodeID, member, "")
	packet, err := h.memory.Assemble(h.ctx, profile, speaker, conversation, query)
	must(t, err)
	return packet
}

func (h *testHub) seedFact(t *testing.T, nodeID, member string, req memory.MemoryWrite) int64 {
	t.Helper()
	_, speaker := h.actor(t, nodeID, member, "")
	id, err := h.memory.CommitExplicit(h.ctx, speaker.Policy.WriteAuthority, req)
	must(t, err)
	return id
}

func (h *testHub) sessionIndex(t *testing.T, conv, userText string) int {
	t.Helper()
	return sqlValue[int](t, h, `SELECT turn_index FROM session_turns WHERE hub_conversation_id = ? AND user_text = ?`, conv, userText)
}

func sqlValue[T any](t *testing.T, h *testHub, query string, args ...any) T {
	t.Helper()
	var value T
	must(t, h.db.SQL().QueryRowContext(h.ctx, query, args...).Scan(&value))
	return value
}

func (h *testHub) httpServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(h.bridge.Handler())
	t.Cleanup(s.Close)
	return s
}

func request(t *testing.T, server *httptest.Server, method, path string, data any, bearer, ingress bool) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	t.Cleanup(cancel)
	var body io.Reader
	if data != nil {
		raw, err := json.Marshal(data)
		must(t, err)
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, server.URL+path, body)
	must(t, err)
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer {
		req.Header.Set("Authorization", "Bearer "+bridgeToken)
	}
	if ingress {
		req.Header.Set("X-Ingress-Path", "/api/hassio_ingress/example")
	}
	resp, err := server.Client().Do(req)
	must(t, err)
	t.Cleanup(func() { closeFixture(t, resp.Body) })
	return resp
}

func readBody(t *testing.T, resp *http.Response, status int) []byte {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	must(t, err)
	if resp.StatusCode != status {
		t.Fatalf("HTTP %s %s: got %d, want %d: %s", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, status, body)
	}
	return body
}

type wireEvent struct {
	Kind brain.TurnEventKind
	Data json.RawMessage
}

func readSSE(t *testing.T, resp *http.Response) []wireEvent {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		readBody(t, resp, http.StatusOK)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("SSE content type = %q", got)
	}
	var events []wireEvent
	var current wireEvent
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			current.Kind = brain.TurnEventKind(strings.TrimPrefix(line, "event: "))
		case strings.HasPrefix(line, "data: "):
			current.Data = json.RawMessage(strings.TrimPrefix(line, "data: "))
		case line == "":
			if current.Kind == "" || !json.Valid(current.Data) {
				t.Fatalf("invalid SSE event %+v", current)
			}
			if current.Kind == brain.EventError {
				t.Fatalf("SSE generation error: %s", current.Data)
			}
			events = append(events, current)
			current = wireEvent{}
		}
	}
	must(t, scanner.Err())
	if current.Kind != "" {
		t.Fatal("SSE ended mid-event")
	}
	return events
}

type wireTurn struct {
	TurnID       string                 `json:"turn_id"`
	Conversation string                 `json:"hub_conversation_id"`
	Status       brain.GenerationStatus `json:"status"`
}

func streamTurn(t *testing.T, server *httptest.Server, in habridge.TurnRequest) []wireEvent {
	t.Helper()
	return readSSE(t, request(t, server, http.MethodPost, "/api/v1/turn/stream", in, true, false))
}

func wireOutcome(t *testing.T, events []wireEvent, wantContinue bool) wireTurn {
	t.Helper()
	var done wireTurn
	var continues int
	for _, ev := range events {
		switch ev.Kind {
		case brain.EventGenerationDone:
			if done.TurnID != "" {
				t.Fatal("duplicate generation_done event")
			}
			must(t, json.Unmarshal(ev.Data, &done))
		case brain.EventContinueConversation:
			continues++
			var data struct {
				Continue *bool `json:"continue"`
			}
			must(t, json.Unmarshal(ev.Data, &data))
			if data.Continue == nil || *data.Continue != wantContinue {
				t.Fatalf("continue_conversation = %s, want %t", ev.Data, wantContinue)
			}
		}
	}
	if continues != 1 || done.Status != brain.GenSucceeded || done.TurnID == "" || done.Conversation == "" {
		t.Fatalf("incomplete SSE outcome: %+v", events)
	}
	return done
}

func wavFixture(rate, channels, frames int) []byte {
	dataBytes := frames * channels * 2
	wav := make([]byte, 44+dataBytes)
	copy(wav, "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
	copy(wav[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], uint16(channels))
	binary.LittleEndian.PutUint32(wav[24:], uint32(rate))
	binary.LittleEndian.PutUint32(wav[28:], uint32(rate*channels*2))
	binary.LittleEndian.PutUint16(wav[32:], uint16(channels*2))
	binary.LittleEndian.PutUint16(wav[34:], 16)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], uint32(dataBytes))
	for i := 0; i < dataBytes; i += 2 {
		// The two input channels are constant 1000 and 3000, averaging to 2000.
		binary.LittleEndian.PutUint16(wav[44+i:], uint16(1000+2000*((i/2)%channels)))
	}
	return wav
}

func validateWAV(t *testing.T, wav []byte) []byte {
	t.Helper()
	u16, u32 := binary.LittleEndian.Uint16, binary.LittleEndian.Uint32
	if len(wav) <= 44 || string(wav[:4]) != "RIFF" || string(wav[8:16]) != "WAVEfmt " ||
		u32(wav[4:]) != uint32(len(wav)-8) || u32(wav[16:]) != 16 || u16(wav[20:]) != 1 ||
		u16(wav[22:]) != 1 || u32(wav[24:]) != 16000 || u32(wav[28:]) != 32000 ||
		u16(wav[32:]) != 2 || u16(wav[34:]) != 16 || string(wav[36:40]) != "data" ||
		u32(wav[40:]) != uint32(len(wav)-44) || len(wav)%2 != 0 {
		t.Fatalf("want a nonempty canonical 16 kHz mono PCM16 WAV, got %d bytes, header %x", len(wav), wav[:min(44, len(wav))])
	}
	return wav[44:]
}

func await[T any](t *testing.T, ctx context.Context, ch <-chan T, what string) T {
	t.Helper()
	select {
	case result, ok := <-ch:
		if !ok {
			t.Fatalf("channel closed waiting for %s", what)
		}
		return result
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", what, ctx.Err())
		var zero T
		return zero
	}
}

func eventually(t *testing.T, check func() bool, what string) {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for !check() {
		select {
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", what)
		case <-ticker.C:
		}
	}
}

// acceptanceArtifact leaves one independently rerunnable report per acceptance test.
func acceptanceArtifact(t *testing.T, inputs any) map[string]any {
	t.Helper()
	dir := os.Getenv("E2E_ARTIFACT_DIR")
	if dir == "" {
		// Unlike t.TempDir, this leaves the path printed by -v available after Go exits.
		var err error
		dir, err = os.MkdirTemp(os.TempDir(), "family-agent-e2e-")
		must(t, err)
	} else {
		must(t, os.MkdirAll(dir, 0o700))
	}
	started := time.Now()
	results := make(map[string]any)
	t.Cleanup(func() {
		status := "passed"
		if t.Failed() {
			status = "failed"
		} else if t.Skipped() {
			status = "skipped"
		}
		report := struct {
			Test      string         `json:"test"`
			Command   string         `json:"rerun_command"`
			Configs   [4]string      `json:"example_configs_relative_to_internal_e2e"`
			Inputs    any            `json:"inputs"`
			Results   map[string]any `json:"results"`
			Status    string         `json:"status"`
			ElapsedMS int64          `json:"elapsed_ms"`
		}{t.Name(), "go test -race -v ./internal/e2e", exampleFiles, inputs, results, status, time.Since(started).Milliseconds()}
		f, err := os.CreateTemp(dir, strings.ReplaceAll(t.Name(), "/", "-")+"-*.json")
		must(t, err)
		defer closeFixture(t, f)
		encoder := json.NewEncoder(f)
		encoder.SetIndent("", "  ")
		must(t, encoder.Encode(report))
		t.Logf("E2E artifact: %s", f.Name())
	})
	return results
}

func switchArgs(domainName, service, entity string) string {
	return fmt.Sprintf(`{"domain":%q,"service":%q,"entity_ids":[%q]}`, domainName, service, entity)
}

func (h *testHub) wakeBallot(t *testing.T, claims ...node.WakeClaim) map[string]node.ElectionResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, time.Second)
	defer cancel()
	start := make(chan struct{})
	type vote struct {
		nodeID string
		result node.ElectionResult
		err    error
	}
	out := make(chan vote, len(claims))
	for _, claim := range claims {
		go func() {
			<-start
			result, err := h.nodes.ClaimWake(ctx, claim)
			out <- vote{claim.NodeID, result, err}
		}()
	}
	close(start)
	result := make(map[string]node.ElectionResult, len(claims))
	for range claims {
		v := await(t, ctx, out, "wake ballot")
		must(t, v.err)
		result[v.nodeID] = v.result
	}
	return result
}

type leaseObservation struct {
	Samples   int
	ElapsedMS int64
	Expired   bool
}

func (h *testHub) silentStateLease(t *testing.T, ttl, toolDuration time.Duration) (node.ElectionResult, <-chan leaseObservation) {
	t.Helper()
	epoch := time.Now()
	// The config stores whole seconds. Accelerate the production node clock
	// so the fixture's one-second lease corresponds to the bridge's short TTL.
	scale := float64(time.Second) / float64(ttl)
	h.nodes.SetClock(func() time.Time { return epoch.Add(time.Duration(float64(time.Since(epoch)) * scale)) })
	lease, err := h.nodes.ClaimWake(h.ctx, node.WakeClaim{NodeID: study, SpeechRMSdB: -20, NoiseFloordB: -40})
	must(t, err)
	if !lease.Won || lease.LeaseID == "" {
		t.Fatalf("no starting lease: %+v", lease)
	}
	observed := make(chan leaseObservation, 1)
	h.home.beforeGetState = func(ctx context.Context, _ string) error {
		start := time.Now()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		finish := time.NewTimer(toolDuration)
		defer finish.Stop()
		var o leaseObservation
		for {
			o.Samples++
			o.Expired = o.Expired || !h.nodes.IsLeaseActive(lease.LeaseID)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
			case <-finish.C:
				o.Expired = o.Expired || !h.nodes.IsLeaseActive(lease.LeaseID)
				o.ElapsedMS = time.Since(start).Milliseconds()
				observed <- o
				return nil
			}
		}
	}
	return lease, observed
}

func (h *testHub) expectAnnouncement(t *testing.T, nodeID string, index int, message string, volume int) {
	t.Helper()
	profile, ok := h.nodes.Profile(nodeID)
	if !ok {
		t.Fatalf("unknown announcement node %q", nodeID)
	}
	got := h.home.RecordedAnnouncements()
	want := homebus.Announcement{AssistEntityID: profile.AssistEntityID, Message: message, VolumePct: volume}
	if len(got) != index+1 || got[index] != want {
		t.Fatalf("announcement %d: want %+v, got %+v", index, want, got)
	}
}

func (h *testHub) createSchedule(t *testing.T, spec scheduler.ScheduleSpec) int64 {
	t.Helper()
	spec.CreatedBy = adult
	id, err := h.scheduler.Create(h.ctx, spec)
	must(t, err)
	return id
}

func (h *testHub) nextRun(t *testing.T, id int64) time.Time {
	t.Helper()
	value := sqlValue[string](t, h, `SELECT next_run_at FROM schedules WHERE id = ?`, id)
	at, err := store.ParseTime(value)
	must(t, err)
	return at
}

func (h *testHub) restartScheduler(t *testing.T, clock func() time.Time) {
	t.Helper()
	must(t, h.memory.Close())
	must(t, h.db.Close())
	reopened, err := store.Open(h.dbPath)
	must(t, err)
	t.Cleanup(func() { closeFixture(t, reopened) })
	h.db = reopened
	h.nodes = node.NewHubManager(reopened, h.home, h.cfg.Nodes, h.tz)
	h.nodes.SetClock(clock)
	h.scheduler = scheduler.NewSQLiteEngine(reopened, h.nodes, h.home, h.voice, h.tz)
	h.scheduler.SetClock(clock)
}

func (h *testHub) startScheduler(t *testing.T) {
	t.Helper()
	h.home.subscribed = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(h.ctx)
	done := make(chan error, 1)
	go func() { done <- h.scheduler.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("scheduler run exited with %v", err)
		}
	})
	waitCtx, stopWaiting := context.WithTimeout(ctx, time.Second)
	defer stopWaiting()
	await(t, waitCtx, h.home.subscribed, "scheduler HA subscription")
}

func (h *testHub) checkBridgeAudio(t *testing.T, server *httptest.Server, uncached string) map[string]int {
	t.Helper()
	want := h.cfg.Hub.Speech.Placeholder.Phrases["checking_info"]
	if want == "" {
		t.Fatal("example config did not define the requested placeholder")
	}
	sizes := make(map[string]int)
	for _, sample := range []struct{ text, cache string }{{want, "hit"}, {uncached, "miss"}} {
		res := request(t, server, http.MethodPost, "/api/v1/tts", map[string]string{"text": sample.text}, true, false)
		body := readBody(t, res, http.StatusOK)
		if ct, cache := res.Header.Get("Content-Type"), res.Header.Get("X-Placeholder-Cache"); ct != "audio/wav" || cache != sample.cache {
			t.Fatalf("TTS %q: Content-Type=%q cache=%q; want audio/wav and %s", sample.text, ct, cache, sample.cache)
		}
		sizes[sample.cache+"_pcm_bytes"] = len(validateWAV(t, body))
	}
	normalized, err := speech.NormalizeWAVTo16kMonoPCM16(wavFixture(24000, 2, 240))
	must(t, err)
	pcm := validateWAV(t, normalized)
	if len(pcm) != 320 { // 10 ms at 16 kHz, 2 bytes per frame.
		t.Fatalf("24 kHz -> 16 kHz normalization produced %d bytes, want 320", len(pcm))
	}
	for i := 0; i < len(pcm); i += 2 {
		if value := binary.LittleEndian.Uint16(pcm[i:]); value != 2000 {
			t.Fatalf("downmix frame %d = %d, want average of 1000 and 3000", i/2, value)
		}
	}
	sizes["normalized_pcm_bytes"] = len(pcm)
	return sizes
}

func assertTextClause(t *testing.T, events []wireEvent, want string) {
	t.Helper()
	var text string
	for _, ev := range events {
		if ev.Kind == brain.EventTextClause {
			var clause struct {
				Text string `json:"text"`
			}
			must(t, json.Unmarshal(ev.Data, &clause))
			text += clause.Text
		}
	}
	if text != want {
		t.Fatalf("SSE text clauses = %q, want %q", text, want)
	}
}

func (h *testHub) executeAudited(t *testing.T, nodeID, member string, call tools.ToolCall) (tools.ToolResult, []homebus.ServiceCall, []store.ToolAuditRecord) {
	t.Helper()
	turnID := "guard-" + call.CallID
	profile, speaker := h.actor(t, nodeID, member, turnID)
	must(t, h.db.InsertTurnAuditStart(h.ctx, store.TurnAuditRecord{
		TurnID: turnID, HubConversationID: "conversation-" + turnID, NodeID: profile.NodeID,
		RoomID: profile.RoomID, SpeakerKind: string(speaker.Kind), MemberID: speaker.MemberID,
		Transcript: call.CallID, CreatedAt: time.Now(),
	}))
	before := len(h.home.RecordedCalls())
	result := h.registry.Execute(h.ctx, profile, speaker, call)
	audits, err := h.db.ListToolAuditsByTurn(h.ctx, turnID)
	must(t, err)
	return result, h.home.RecordedCalls()[before:], audits
}

func (h *testHub) observeScheduleConfirmation(t *testing.T, in brain.TurnInput, title, message, wantReply string) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, time.Second)
	defer cancel()
	events := h.brain.RunTurn(ctx, in)
	for {
		ev := await(t, ctx, events, "timer confirmation")
		switch ev.Kind {
		case brain.EventError, brain.EventGenerationDone:
			t.Fatalf("turn ended without a timer confirmation: %+v", ev)
		case brain.EventTextClause:
			if ev.Text != wantReply {
				t.Fatalf("timer confirmation = %q, want %q", ev.Text, wantReply)
			}
			id := sqlValue[int64](t, h, `SELECT id FROM schedules WHERE title = ? AND status = 'active' AND message = ?`, title, message)
			requests := h.model.Requests()
			if len(requests) != 2 || len(requests[1].Input) != 3 || requests[1].Input[2].Type != "function_call_output" {
				t.Fatalf("confirmation lacked the schedule tool result: %+v", requests)
			}
			var created struct {
				ID int64 `json:"id"`
			}
			must(t, json.Unmarshal([]byte(requests[1].Input[2].Output), &created))
			end := collectTurn(t, ctx, events)
			if created.ID != id || end.audit.GenerationStatus != brain.GenSucceeded || end.err != nil {
				t.Fatalf("schedule confirmation ID=%d persisted ID=%d turn audit=%+v err=%v", created.ID, id, end.audit, end.err)
			}
			return id
		}
	}
}
