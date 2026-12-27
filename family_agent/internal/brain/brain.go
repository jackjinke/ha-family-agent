// Package brain owns conversation continuation, generation, and playback-gated curation.
package brain

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/memory"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/speech"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/store"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/tools"
)

type TurnEventKind string

const (
	EventPlaceholder          TurnEventKind = "placeholder"
	EventTextClause           TurnEventKind = "text_clause"
	EventToolStarted          TurnEventKind = "tool_started"
	EventContinueConversation TurnEventKind = "continue_conversation"
	EventGenerationDone       TurnEventKind = "generation_done"
	EventError                TurnEventKind = "error"
)

type GenerationStatus string

const (
	GenInProgress GenerationStatus = "in_progress"
	GenSucceeded  GenerationStatus = "succeeded"
	GenCancelled  GenerationStatus = "cancelled"
	GenFailed     GenerationStatus = "failed"
)

type PlaybackStatus string

const (
	PlaybackUnobserved         PlaybackStatus = "unobserved"
	PlaybackConfirmedCompleted PlaybackStatus = "confirmed_completed"
	PlaybackCancelled          PlaybackStatus = "cancelled"
	PlaybackFailed             PlaybackStatus = "failed"
)

type PlaybackOutcome struct {
	Status PlaybackStatus
	Err    error
}

type TurnAudit struct {
	TurnID, HubConversationID, HAConversationID, NodeID, RoomID string
	SpeakerKind                                                 domain.IdentityKind
	MemberID, PlaceholderKey                                    string
	TTFAMS, TotalMS                                             int64
	GenerationStatus                                            GenerationStatus
	PlaybackStatus                                              PlaybackStatus
}

type TurnEvent struct {
	Kind                           TurnEventKind
	PlaceholderKey, Text, ToolName string
	Continue                       bool
	SoftFollowUp                   bool
	FollowUpWaitMS                 int
	Audit                          *TurnAudit
	Err                            error
}

type TurnInput struct {
	TurnID, HubConversationID, HAConversationID, HAUserID string
	ContinuationVerified                                  bool
	SoftFollowUp                                          bool
	TurnIndex                                             int
	LeaseID                                               string
	Node                                                  domain.NodeProfile
	Speaker                                               domain.SpeakerContext
	WakeSpeaker                                           domain.SpeakerSummary
	Transcript                                            string
	ReceivedAt                                            time.Time
	TransportMode                                         string
}

type Engine interface {
	RunTurn(ctx context.Context, in TurnInput) <-chan TurnEvent
	AcknowledgePlayback(turnID string, outcome PlaybackOutcome)
}

const (
	transportHubAPI      = "hubapi"
	transportNodeLink    = "nodelink"
	defaultMaxToolRounds = 4
	defaultGraceMS       = 400
	defaultFollowUpTTL   = 30 * time.Second
	turnAuditTimeout     = 75 * time.Millisecond
)

type uiSlotKey struct {
	HAUserID                 string
	ExpectedHAConversationID string
}

type followUpSlot struct {
	PersonalReminder  bool
	SourceTurnID      string
	HubConversationID string
	PrincipalKind     domain.IdentityKind
	PrincipalMemberID string
	TurnIndex         int
	ExpiresAt         time.Time
}

func (s followUpSlot) matches(in TurnInput) bool {
	return s.PrincipalKind == in.Speaker.Kind && s.PrincipalMemberID == in.Speaker.MemberID &&
		!in.ReceivedAt.After(s.ExpiresAt) && s.TurnIndex < in.Speaker.Policy.MaxFollowUpTurns
}

type pendingPlayback struct {
	transportMode string
	turn          memory.CompletedTurn
}

type convSnapshot struct {
	sigs      map[string]string
	extra     string
	updatedAt time.Time
}

type TurnEngine struct {
	db               *store.DB
	mem              memory.Store
	reg              tools.Registry
	llmClient        llm.Client
	sp               speech.Provider
	household        config.HouseholdConfig
	softFollowUpMS   int
	promptTmpl       *template.Template
	stateTmpl        *template.Template
	tz               *time.Location
	model            string
	reasoningEffort  string
	maxToolRounds    int
	mu               sync.Mutex
	clock            func() time.Time
	placeholderGrace time.Duration
	thinkingGrace    time.Duration
	pulseInitial     time.Duration
	pulseInterval    time.Duration
	followUpTTL      time.Duration
	directSlots      map[string]followUpSlot
	activeDirect     map[string]string
	uiSlots          map[uiSlotKey]followUpSlot
	pendingAck       map[string]pendingPlayback
	convSnaps        map[string]convSnapshot
}

var _ Engine = (*TurnEngine)(nil)

func NewTurnEngine(db *store.DB, mem memory.Store, reg tools.Registry, llmClient llm.Client, sp speech.Provider, cfg config.HubConfig, tz *time.Location) *TurnEngine {
	if tz == nil && cfg.Household.Timezone != "" {
		tz, _ = time.LoadLocation(cfg.Household.Timezone)
	}
	return &TurnEngine{
		db: db, mem: mem, reg: reg, llmClient: llmClient, sp: sp,
		household:      cfg.Household,
		softFollowUpMS: cfg.FollowUp.SoftWaitMS,
		promptTmpl:     loadOptionalTemplate(cfg.Household.PromptTemplateFile),
		stateTmpl:  loadOptionalTemplate(cfg.Household.StateTemplateFile),
		tz:         cmp.Or(tz, time.UTC),
		model:      cfg.LLM.Model, reasoningEffort: strings.TrimSpace(cfg.LLM.ReasoningEffort),
		maxToolRounds:    cmp.Or(cfg.LLM.MaxToolRounds, defaultMaxToolRounds),
		clock:            time.Now,
		placeholderGrace: time.Duration(cmp.Or(cfg.Speech.Placeholder.GraceMS, defaultGraceMS)) * time.Millisecond,
		thinkingGrace:    time.Duration(cfg.Speech.Placeholder.ThinkingGraceMS) * time.Millisecond,
		pulseInitial:     4 * time.Second,
		pulseInterval:    6 * time.Second,
		followUpTTL:      defaultFollowUpTTL,
		directSlots:      make(map[string]followUpSlot),
		activeDirect:     make(map[string]string),
		uiSlots:          make(map[uiSlotKey]followUpSlot),
		pendingAck:       make(map[string]pendingPlayback),
		convSnaps:        make(map[string]convSnapshot),
	}
}

// PreloadHomeSnapshot warms the Home Assistant context snapshot asynchronously
// (called on wake_grant/follow_up_start while the user is still speaking).
func (e *TurnEngine) PreloadHomeSnapshot(ctx context.Context) {
	type preloader interface {
		PreloadHomeSnapshot(context.Context)
	}
	if p, ok := e.reg.(preloader); ok {
		p.PreloadHomeSnapshot(ctx)
	}
}

func (e *TurnEngine) SetThinkingGrace(grace time.Duration) {
	e.mu.Lock()
	e.thinkingGrace = grace
	e.mu.Unlock()
}

func (e *TurnEngine) SetThinkingPulse(initial, interval time.Duration) {
	e.mu.Lock()
	e.pulseInitial = initial
	e.pulseInterval = interval
	e.mu.Unlock()
}

func (e *TurnEngine) SetClock(clock func() time.Time) {
	e.mu.Lock()
	e.clock = clock
	e.mu.Unlock()
}

func (e *TurnEngine) SetPlaceholderGrace(grace time.Duration) {
	e.mu.Lock()
	e.placeholderGrace = grace
	e.mu.Unlock()
}

func (e *TurnEngine) SetFollowUpTTL(ttl time.Duration) {
	e.mu.Lock()
	e.followUpTTL = ttl
	e.mu.Unlock()
}

// RunTurn inserts the audit before starting generation. The consumer must
// drain the returned stream or cancel ctx if it no longer needs events.
func (e *TurnEngine) RunTurn(ctx context.Context, in TurnInput) <-chan TurnEvent {
	e.mu.Lock()
	clock, grace, thinkingGrace, pulseInitial, pulseInterval, ttl := e.clock, e.placeholderGrace, e.thinkingGrace, e.pulseInitial, e.pulseInterval, e.followUpTTL
	e.mu.Unlock()
	if in.TurnID == "" {
		in.TurnID = domain.NewID("turn")
	}
	if in.ReceivedAt.IsZero() {
		in.ReceivedAt = clock()
	}
	if in.TransportMode == "" {
		in.TransportMode = transportHubAPI
	}
	var continueReminder bool
	if slot, ok := e.takeFollowUp(in); ok {
		in.HubConversationID, in.TurnIndex = slot.HubConversationID, slot.TurnIndex+1
		continueReminder = slot.PersonalReminder
	} else {
		in.HubConversationID, in.TurnIndex = domain.NewID("conv"), 0
	}
	in.Speaker.Policy.WriteAuthority.SourceTurnID = in.TurnID
	in.Speaker.Policy.WriteAuthority.SourceNodeID = in.Node.NodeID
	var memberID string
	if in.Speaker.Kind == domain.IdentityIdentified {
		memberID = in.Speaker.MemberID
	}
	run := turnRun{
		continueReminder: continueReminder,
		engine:           e, in: in, events: make(chan TurnEvent, 16), now: clock,
		placeholderGrace: grace, thinkingGrace: thinkingGrace, pulseInitial: pulseInitial, pulseInterval: pulseInterval, followUpTTL: ttl,
		audit: TurnAudit{
			TurnID: in.TurnID, HubConversationID: in.HubConversationID, HAConversationID: in.HAConversationID,
			NodeID: in.Node.NodeID, RoomID: in.Node.RoomID, SpeakerKind: in.Speaker.Kind, MemberID: memberID,
			GenerationStatus: GenInProgress, PlaybackStatus: PlaybackUnobserved,
		},
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), turnAuditTimeout)
	err := e.db.InsertTurnAuditStart(auditCtx, store.TurnAuditRecord{
		TurnID: in.TurnID, HubConversationID: in.HubConversationID, HAConversationID: in.HAConversationID,
		NodeID: in.Node.NodeID, RoomID: in.Node.RoomID, SpeakerKind: string(in.Speaker.Kind), MemberID: memberID,
		Transcript: in.Transcript, CreatedAt: in.ReceivedAt,
	})
	cancel()
	if err != nil {
		e.finishFollowUp(&run, false, time.Time{})
		run.audit.GenerationStatus = generationStatus(ctx, err)
		run.audit.TotalMS = run.elapsedMS(clock())
		run.endEvents(ctx, err)
		close(run.events)
	} else {
		e.mu.Lock()
		// A disconnect can acknowledge playback before generation reaches
		// its terminal event. Reserve the entry before returning the stream.
		e.pendingAck[in.TurnID] = pendingPlayback{transportMode: in.TransportMode}
		e.mu.Unlock()
		go run.run(ctx)
	}
	return run.events
}

func (e *TurnEngine) takeFollowUp(in TurnInput) (followUpSlot, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch in.TransportMode {
	case transportNodeLink:
		e.activeDirect[in.Node.NodeID] = in.TurnID
		if !in.ContinuationVerified {
			delete(e.directSlots, in.Node.NodeID)
			break
		}
		slot, ok := e.directSlots[in.Node.NodeID]
		if ok && slot.HubConversationID == in.HubConversationID && slot.matches(in) {
			delete(e.directSlots, in.Node.NodeID)
			return slot, true
		}
	case transportHubAPI:
		if !in.ContinuationVerified || in.HAUserID == "" || in.HAConversationID == "" {
			break
		}
		key := uiSlotKey{in.HAUserID, in.HAConversationID}
		slot, ok := e.uiSlots[key]
		if ok && slot.matches(in) {
			delete(e.uiSlots, key)
			return slot, true
		}
	}
	return followUpSlot{}, false
}

func (e *TurnEngine) finishFollowUp(run *turnRun, wantContinue bool, expiresAt time.Time) bool {
	in := run.in
	personal := wantContinue && !run.usedTools && in.Speaker.Kind == domain.IdentityIdentified &&
		tools.IsPersonalReminderRequest(in.Transcript)
	e.mu.Lock()
	defer e.mu.Unlock()
	if in.TransportMode == transportNodeLink {
		// A new turn on this node may have started while the previous one
		// was generating; the older turn must not rearm its dialogue.
		if e.activeDirect[in.Node.NodeID] != in.TurnID {
			return false
		}
		delete(e.activeDirect, in.Node.NodeID)
	}
	if !wantContinue {
		return false
	}
	slot := followUpSlot{
		PersonalReminder: personal,
		SourceTurnID:     in.TurnID, HubConversationID: in.HubConversationID, TurnIndex: in.TurnIndex,
		PrincipalKind: in.Speaker.Kind, PrincipalMemberID: in.Speaker.MemberID, ExpiresAt: expiresAt,
	}
	if in.TransportMode == transportNodeLink {
		e.directSlots[in.Node.NodeID] = slot
	} else {
		e.uiSlots[uiSlotKey{in.HAUserID, in.HAConversationID}] = slot
	}
	return true
}

func (e *TurnEngine) disarmFollowUp(in TurnInput) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if in.TransportMode == transportNodeLink {
		if e.directSlots[in.Node.NodeID].SourceTurnID == in.TurnID {
			delete(e.directSlots, in.Node.NodeID)
		}
	} else {
		key := uiSlotKey{in.HAUserID, in.HAConversationID}
		if e.uiSlots[key].SourceTurnID == in.TurnID {
			delete(e.uiSlots, key)
		}
	}
}

func (e *TurnEngine) AcknowledgePlayback(turnID string, outcome PlaybackOutcome) {
	e.mu.Lock()
	pending, ok := e.pendingAck[turnID]
	delete(e.pendingAck, turnID)
	e.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.db.UpdateTurnAuditPlayback(ctx, turnID, string(outcome.Status), errorText(outcome.Err)); err != nil {
		slog.Error("Could not record turn playback", "turn_id", turnID, "error", err)
		return
	}
	if !ok || !pending.turn.WriteAuthority.HasWriteScopes() {
		return
	}
	switch pending.transportMode {
	case transportHubAPI:
		if outcome.Status == PlaybackUnobserved {
			e.mem.EnqueueCuration(pending.turn)
		}
	case transportNodeLink:
		if outcome.Status == PlaybackConfirmedCompleted {
			e.mem.EnqueueCuration(pending.turn)
		}
	}
}

type turnRun struct {
	continueReminder       bool
	usedTools              bool
	engine                 *TurnEngine
	in                     TurnInput
	events                 chan TurnEvent
	now                    func() time.Time
	placeholderGrace       time.Duration
	thinkingGrace          time.Duration
	thinkingCh             <-chan time.Time
	pulseInitial           time.Duration
	pulseInterval          time.Duration
	pulseTimer             *time.Timer
	pulseCh                <-chan time.Time
	audit                  TurnAudit
	assistant              strings.Builder
	touchedPrivate         bool
	silent                 bool
	emittedAudio           bool
	emittedText            bool
	emittedToolPlaceholder bool
	followUpTTL            time.Duration
}

func (r *turnRun) run(ctx context.Context) {
	defer close(r.events)
	err := ctx.Err()
	if err == nil {
		if r.in.Speaker.Source == identity.VoiceConflict {
			// Do not let a new voice complete another person's action, even
			// if the fragment would be executable on its own.
			text := "I couldn't verify the same speaker. Please wake me again and repeat the full request."
			if strings.HasPrefix(strings.ToLower(r.engine.household.Language), "zh") {
				text = "没能确认是同一位说话人，请重新唤醒我，完整说一遍。"
			}
			r.assistant.WriteString(text)
			err = r.emitAudio(ctx, TurnEvent{Kind: EventTextClause, Text: text})
		} else {
			err = r.generate(ctx)
		}
	}
	if err == nil {
		err = ctx.Err()
	}

	sensitivity := domain.SensitivityNormal
	if r.touchedPrivate {
		sensitivity = domain.SensitivityPrivate
	}
	in, e := r.in, r.engine
	assistant := strings.TrimSpace(r.assistant.String())
	if err == nil && !r.silent && in.Speaker.Source != identity.VoiceConflict {
		err = e.mem.AppendSessionTurn(ctx, memory.SessionTurn{
			HubConversationID: in.HubConversationID, HAConversationID: in.HAConversationID, TurnIndex: in.TurnIndex,
			RoomID: in.Node.RoomID, NodeID: in.Node.NodeID, SpeakerKind: in.Speaker.Kind, MemberID: r.audit.MemberID,
			Sensitivity: sensitivity, UserText: in.Transcript, AssistantText: assistant, CreatedAt: in.ReceivedAt,
		})
	}

	finishedAt := r.now()
	r.audit.TotalMS = r.elapsedMS(finishedAt)
	r.audit.GenerationStatus = generationStatus(ctx, err)
	// Cancellation must not prevent the terminal audit update, or let a
	// blocked audit hold the voice stream open indefinitely.
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), turnAuditTimeout)
	auditErr := e.db.FinishTurnAuditGeneration(auditCtx, in.TurnID, r.audit.RoomID, assistant, r.audit.PlaceholderKey,
		r.audit.TTFAMS, r.audit.TotalMS, string(r.audit.GenerationStatus), errorText(err), finishedAt)
	cancel()
	if auditErr != nil {
		err = errors.Join(err, auditErr)
		r.audit.GenerationStatus = generationStatus(ctx, err)
	}

	succeeded := r.audit.GenerationStatus == GenSucceeded
	e.mu.Lock()
	if pending, awaitingPlayback := e.pendingAck[in.TurnID]; succeeded && !r.silent && awaitingPlayback {
		pending.turn = memory.CompletedTurn{
			TurnID: in.TurnID, HubConversationID: in.HubConversationID, Node: in.Node, Speaker: in.Speaker,
			WriteAuthority: in.Speaker.Policy.WriteAuthority, UserText: in.Transcript, AssistantText: assistant,
			TurnSensitivity: sensitivity, CompletedAt: finishedAt,
		}
		e.pendingAck[in.TurnID] = pending
	} else {
		delete(e.pendingAck, in.TurnID)
	}
	e.mu.Unlock()

	// Arm before publishing: the receiver may start a new turn as soon as
	// it sees the continuation event.
	hardFollowUp := succeeded && ctx.Err() == nil && !r.silent && r.canFollowUp() && wantsFollowUp(assistant)
	softWaitMS := r.softFollowUpWaitMS()
	softFollowUp := false
	followUpWaitMS := 0
	if !hardFollowUp && succeeded && ctx.Err() == nil && !r.silent && r.canFollowUp() &&
		in.TransportMode == transportNodeLink && in.Speaker.Source != identity.VoiceConflict &&
		softWaitMS > 0 && !isTerminalTurn(in.Transcript, assistant) {
		softFollowUp = true
		followUpWaitMS = softWaitMS
	}
	wantContinue := hardFollowUp || softFollowUp
	wantContinue = e.finishFollowUp(r, wantContinue, finishedAt.Add(r.followUpTTL))
	if !wantContinue {
		softFollowUp = false
		followUpWaitMS = 0
	}
	if succeeded && r.emit(ctx, TurnEvent{
		Kind:           EventContinueConversation,
		Continue:       wantContinue,
		SoftFollowUp:   softFollowUp,
		FollowUpWaitMS: followUpWaitMS,
	}) != nil && wantContinue {
		e.disarmFollowUp(in)
	}
	r.endEvents(ctx, err)
}

func generationStatus(ctx context.Context, err error) GenerationStatus {
	if err == nil {
		return GenSucceeded
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return GenCancelled
	}
	return GenFailed
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (r *turnRun) endEvents(ctx context.Context, err error) {
	if err != nil {
		r.emitTerminal(ctx, TurnEvent{Kind: EventError, Err: err})
	}
	r.emitTerminal(ctx, TurnEvent{Kind: EventGenerationDone, Audit: &r.audit})
}

func (r *turnRun) emit(ctx context.Context, event TurnEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case r.events <- event:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *turnRun) emitTerminal(ctx context.Context, event TurnEvent) {
	select {
	case r.events <- event:
	case <-ctx.Done():
		// A full buffer must not hide the terminal audit or make cancellation
		// wait for the consumer. Only the publisher can refill it.
		select {
		case r.events <- event:
			return
		default:
		}
		select {
		case <-r.events:
		default:
		}
		r.events <- event
	}
}

func (r *turnRun) emitAudio(ctx context.Context, event TurnEvent) error {
	if err := r.emit(ctx, event); err != nil {
		return err
	}
	if !r.emittedAudio {
		r.audit.TTFAMS = r.elapsedMS(r.now())
		r.emittedAudio = true
	}
	return nil
}

func (r *turnRun) elapsedMS(at time.Time) int64 {
	return max(0, at.Sub(r.in.ReceivedAt).Milliseconds())
}

func (r *turnRun) canFollowUp() bool {
	in := r.in
	return in.TurnIndex < in.Speaker.Policy.MaxFollowUpTurns &&
		(in.TransportMode == transportNodeLink || in.TransportMode == transportHubAPI && in.HAUserID != "")
}

func (r *turnRun) softFollowUpWaitMS() int {
	if r.in.Node.SoftFollowUpWaitMS >= 0 {
		return r.in.Node.SoftFollowUpWaitMS
	}
	return r.engine.softFollowUpMS
}

func (r *turnRun) generate(ctx context.Context) error {
	e := r.engine
	var snap *homebus.HomeSnapshot
	if sp, ok := e.reg.(interface {
		HomeSnapshot(context.Context, time.Duration) *homebus.HomeSnapshot
	}); ok {
		snap = sp.HomeSnapshot(ctx, 15*time.Second)
	}
	if snap != nil && r.in.Node.NodeID != "" {
		if area := snap.ResolveNodeArea(r.in.Node.NodeID, r.in.Node.HAAreaID, r.in.Node.HAMAC, r.in.Node.HADeviceName); area.AreaID != "" {

			prevRoom := r.in.Node.RoomID
			r.in.Node.HAAreaID = area.AreaID
			r.in.Node.RoomID = area.AreaID
			r.audit.RoomID = area.AreaID
			if prevRoom != "" && prevRoom != area.AreaID {
				r.in.Speaker.Policy.AllowedReadScopes = remapRoomScope(r.in.Speaker.Policy.AllowedReadScopes, prevRoom, area.AreaID)
				r.in.Speaker.Policy.WriteAuthority.AllowedWriteScopes = remapRoomScope(r.in.Speaker.Policy.WriteAuthority.AllowedWriteScopes, prevRoom, area.AreaID)
			}
		}
	}
	if snap != nil {
		if rf, ok := e.reg.(interface {
			FilterHomeSnapshotForRole(domain.NodeProfile, domain.Role, *homebus.HomeSnapshot) *homebus.HomeSnapshot
		}); ok {
			snap = rf.FilterHomeSnapshotForRole(r.in.Node, r.in.Speaker.Policy.ToolRole, snap)
		} else if nf, ok := e.reg.(interface {
			FilterHomeSnapshotForNode(domain.NodeProfile, *homebus.HomeSnapshot) *homebus.HomeSnapshot
		}); ok {
			snap = nf.FilterHomeSnapshotForNode(r.in.Node, snap)
		}
	}
	in := r.in
	packet, err := e.mem.Assemble(ctx, in.Node, in.Speaker, in.HubConversationID, in.Transcript)
	if err != nil {
		return err
	}
	r.touchedPrivate = packet.ReadPrivate || explicitPrivateRequest(in.Transcript)

	data := buildPromptData(e.household, in.Node, in.Speaker, in.WakeSpeaker, packet, snap, r.canFollowUp(), in.Speaker.Policy.WriteAuthority.HasWriteScopes())
	if data.CurrentArea.AreaID != "" && r.in.Node.NodeID != "" {
		r.audit.RoomID = data.CurrentArea.AreaID
	}
	var prevSigs map[string]string
	var prevExtra string
	if in.TurnIndex > 0 && in.HubConversationID != "" {
		e.mu.Lock()
		if cs, ok := e.convSnaps[in.HubConversationID]; ok {
			prevSigs = cs.sigs
			prevExtra = cs.extra
		}
		e.mu.Unlock()
	}

	userMsg, extraState := buildUserMessage(in.Transcript, in.ReceivedAt, e.tz, data, e.stateTmpl, prevSigs, prevExtra, in.SoftFollowUp)
	if snap != nil && in.HubConversationID != "" {
		currSigs := snap.ControllableSignatures(nil)
		now := r.now()
		e.mu.Lock()
		for k, v := range e.convSnaps {
			if now.Sub(v.updatedAt) > 30*time.Minute {
				delete(e.convSnaps, k)
			}
		}
		e.convSnaps[in.HubConversationID] = convSnapshot{sigs: currSigs, extra: extraState, updatedAt: now}
		e.mu.Unlock()
	}

	workingInput := make([]llm.ResponseItem, 0, 2*len(packet.RecentTurns)+1)
	for _, turn := range packet.RecentTurns {
		workingInput = append(workingInput, llm.NewUserMessage(turn.UserText), llm.NewAssistantMessage(turn.AssistantText))
	}
	workingInput = append(workingInput, llm.NewUserMessage(userMsg))

	defs := e.reg.Definitions(in.Node, in.Speaker.Policy)
	var specs []llm.ToolSpec
	if len(defs) > 0 {
		specs = make([]llm.ToolSpec, 0, len(defs))
		for _, def := range defs {
			specs = append(specs, llm.ToolSpec{Name: def.Name, Description: def.Description, Parameters: def.Parameters})
		}
	}
	instructions := buildInstructions(e.promptTmpl, data)

	if r.thinkingGrace > 0 && in.TransportMode == transportNodeLink {
		delay := r.thinkingGrace - r.now().Sub(in.ReceivedAt)
		if delay < 0 {
			delay = 0
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		r.thinkingCh = timer.C
	}
	if r.pulseInitial > 0 && r.pulseInterval > 0 && in.TransportMode == transportNodeLink {
		delay := r.pulseInitial - r.now().Sub(in.ReceivedAt)
		if delay < 0 {
			delay = 0
		}
		r.pulseTimer = time.NewTimer(delay)
		defer r.stopPulse()
		r.pulseCh = r.pulseTimer.C
	}
	var seenCalls map[string]struct{}
	for round := 0; ; round++ {
		items, err := r.streamRound(ctx, round == 0 && !r.emittedText, llm.Request{
			Model: e.model, ReasoningEffort: e.reasoningEffort, Instructions: instructions, Input: workingInput, Tools: specs, Store: false,
		})
		if err != nil {
			return err
		}
		var calls []tools.ToolCall
		for _, item := range items {
			if item.Type != "function_call" {
				continue
			}
			if round >= e.maxToolRounds {
				return fmt.Errorf("tool round limit reached (%d)", e.maxToolRounds)
			}
			if item.CallID == "" || item.Name == "" {
				return errors.New("model returned a function call without a call ID or tool name")
			}
			if _, duplicate := seenCalls[item.CallID]; duplicate {
				return fmt.Errorf("model repeated function call ID %q", item.CallID)
			}
			if seenCalls == nil {
				seenCalls = make(map[string]struct{})
			}
			seenCalls[item.CallID] = struct{}{}
			calls = append(calls, tools.ToolCall{CallID: item.CallID, Name: item.Name, Arguments: json.RawMessage(item.Arguments)})
		}
		if len(calls) == 0 {
			return nil
		}
		// A tool call was returned before thinkingGrace elapsed; cancel the initial
		// thinking placeholder so later rounds do not speak it right before the answer.
		r.thinkingCh = nil
		// ResponseItem marshals its original wire item, including opaque
		// reasoning that the model needs to resume a stateless turn.
		workingInput = append(workingInput, items...)
		results, err := r.executeTools(ctx, calls, defs)
		if err != nil {
			return err
		}
		for i, res := range results {
			r.touchedPrivate = r.touchedPrivate || res.TouchedPrivate
			workingInput = append(workingInput, llm.NewFunctionCallOutput(calls[i].CallID, res.Output))
		}
	}
}

func (r *turnRun) streamRound(ctx context.Context, allowSilent bool, req llm.Request) ([]llm.ResponseItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type openResult struct {
		events <-chan llm.StreamEvent
		err    error
	}
	opened := make(chan openResult, 1)
	go func() {
		ev, err := r.engine.llmClient.StreamResponse(ctx, req)
		opened <- openResult{events: ev, err: err}
	}()
	var events <-chan llm.StreamEvent
	for events == nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-r.thinkingCh:
			r.thinkingCh = nil
			if !r.emittedAudio && r.audit.PlaceholderKey == "" {
				if err := r.emitPlaceholderByKey(ctx, "thinking"); err != nil {
					return nil, err
				}
			}
		case <-r.pulseCh:
			if err := r.onThinkingPulse(ctx); err != nil {
				return nil, err
			}
		case res := <-opened:
			if res.err != nil {
				return nil, res.err
			}
			events = res.events
		}
	}
	var splitter ClauseSplitter
	var items []llm.ResponseItem
	var seenText bool
	holdingSilent := allowSilent
	var silentBuf strings.Builder
	emitRaw := func(text string) error {
		if text == "" {
			return nil
		}
		if !seenText && r.assistant.Len() > 0 {
			r.assistant.WriteByte('\n')
		}
		seenText = true
		r.assistant.WriteString(text)
		for _, clause := range splitter.Push(text) {
			r.emittedText = true
			r.stopPulse()
			if err := r.emitAudio(ctx, TurnEvent{Kind: EventTextClause, Text: clause}); err != nil {
				return err
			}
		}
		return nil
	}
	pushText := func(text string) error {
		if text == "" {
			return nil
		}
		if holdingSilent {
			silentBuf.WriteString(text)
			if isSilentSentinelPrefixOrMatch(silentBuf.String()) {
				return nil
			}
			holdingSilent = false
			buffered := silentBuf.String()
			silentBuf.Reset()
			return emitRaw(buffered)
		}
		return emitRaw(text)
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-r.thinkingCh:
			r.thinkingCh = nil
			if !r.emittedAudio && r.audit.PlaceholderKey == "" {
				if err := r.emitPlaceholderByKey(ctx, "thinking"); err != nil {
					return nil, err
				}
			}
		case <-r.pulseCh:
			if err := r.onThinkingPulse(ctx); err != nil {
				return nil, err
			}
		case event, ok := <-events:
			if !ok {
				return nil, cmp.Or(ctx.Err(), io.ErrUnexpectedEOF)
			}
			switch event.Kind {
			case llm.EventTextDelta:
				r.thinkingCh = nil
				if err := pushText(event.TextDelta); err != nil {
					return nil, err
				}
			case llm.EventOutputItemDone:
				if event.Item != nil {
					if event.Item.Type == "function_call" {
						r.thinkingCh = nil
					}
					items = append(items, *event.Item)
				}
			case llm.EventCompleted:
				if len(event.OutputItems) > 0 {
					items = event.OutputItems
				}
				if !seenText && silentBuf.Len() == 0 {
					for _, item := range items {
						if item.Type == "message" && item.Role == "assistant" {
							if err := pushText(item.Content); err != nil {
								return nil, err
							}
						}
					}
				}
				if holdingSilent {
					holdingSilent = false
					buffered := silentBuf.String()
					silentBuf.Reset()
					if isSilentSentinel(buffered) {
						r.silent = true
						r.stopPulse()
						r.assistant.Reset()
						return items, nil
					}
					if err := emitRaw(buffered); err != nil {
						return nil, err
					}
				}
				if clause := splitter.Flush(); clause != "" {
					r.emittedText = true
					if err := r.emitAudio(ctx, TurnEvent{Kind: EventTextClause, Text: clause}); err != nil {
						return nil, err
					}
				}
				return items, nil
			case llm.EventError:
				if event.Err == nil {
					return nil, errors.New("model stream reported an error without a cause")
				}
				return nil, event.Err
			}
		}
	}
}

func (r *turnRun) executeTools(ctx context.Context, calls []tools.ToolCall, defs []tools.ToolDef) ([]tools.ToolResult, error) {
	const memorySave = "memory_save"
	if !r.touchedPrivate {
		for _, call := range calls {
			if call.Name != memorySave {
				continue
			}
			var args struct {
				Sensitivity domain.Sensitivity `json:"sensitivity"`
			}
			if json.Unmarshal(call.Arguments, &args) == nil && args.Sensitivity == domain.SensitivityPrivate {
				r.touchedPrivate = true
				break
			}
		}
	}

	for _, call := range calls {
		if err := r.emit(ctx, TurnEvent{Kind: EventToolStarted, ToolName: call.Name}); err != nil {
			return nil, err
		}
	}

	batchLatency, primaryTool := classifyToolBatch(calls, defs)
	var grace <-chan time.Time
	if !r.emittedToolPlaceholder && !r.emittedText && (r.audit.PlaceholderKey == "" || r.audit.PlaceholderKey == "thinking") {
		switch batchLatency {
		case tools.LatencySlow:
			if err := r.emitPlaceholder(ctx, primaryTool, defs); err != nil {
				return nil, err
			}
		case tools.LatencyFast:
			// Fast mutations complete without a spoken bridge to avoid tailgating the answer.
		default:
			timer := time.NewTimer(r.placeholderGrace)
			defer timer.Stop()
			grace = timer.C
		}
	}

	r.usedTools = true
	toolCtx := tools.WithScheduleRequest(ctx, r.in.Transcript, r.continueReminder)
	if r.touchedPrivate {
		toolCtx = tools.WithPrivateTurnFloor(toolCtx)
	}
	results := make([]tools.ToolResult, len(calls))
	done := make(chan struct{})
	go func() {
		defer close(done)
		var pending sync.WaitGroup
		for i, call := range calls {
			if call.Name == memorySave {
				continue
			}
			pending.Add(1)
			go func() {
				defer pending.Done()
				if toolCtx.Err() == nil {
					results[i] = r.engine.reg.Execute(toolCtx, r.in.Node, r.in.Speaker, call)
				}
			}()
		}
		pending.Wait()

		// A sibling tool can expose private data; no save may run until that is known.
		saveCtx := toolCtx
		if !tools.HasPrivateTurnFloor(saveCtx) {
			for _, result := range results {
				if result.TouchedPrivate {
					saveCtx = tools.WithPrivateTurnFloor(saveCtx)
					break
				}
			}
		}
		for i, call := range calls {
			if call.Name == memorySave && saveCtx.Err() == nil {
				results[i] = r.engine.reg.Execute(saveCtx, r.in.Node, r.in.Speaker, call)
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
			return results, ctx.Err()
		case <-grace:
			grace = nil
			// If the timer and completion are both ready, prefer the
			// completed result rather than speaking an obsolete bridge.
			select {
			case <-done:
				return results, ctx.Err()
			default:
			}
			if err := r.emitPlaceholder(ctx, primaryTool, defs); err != nil {
				return nil, err
			}
		case <-r.pulseCh:
			if err := r.onThinkingPulse(ctx); err != nil {
				return nil, err
			}
		}
	}
}

func classifyToolBatch(calls []tools.ToolCall, defs []tools.ToolDef) (string, string) {
	if len(calls) == 0 {
		return tools.LatencyNormal, ""
	}
	byName := make(map[string]tools.ToolDef, len(defs))
	for _, d := range defs {
		byName[d.Name] = d
	}
	allFast := true
	for _, c := range calls {
		lc := byName[c.Name].LatencyClass
		if lc == tools.LatencySlow {
			return tools.LatencySlow, c.Name
		}
		if lc != tools.LatencyFast {
			allFast = false
		}
	}
	if allFast {
		return tools.LatencyFast, calls[0].Name
	}
	return tools.LatencyNormal, calls[0].Name
}

func (r *turnRun) stopPulse() {
	if r.pulseTimer != nil {
		r.pulseTimer.Stop()
		r.pulseTimer = nil
	}
	r.pulseCh = nil
}

func (r *turnRun) onThinkingPulse(ctx context.Context) error {
	if r.emittedText || r.silent || r.pulseTimer == nil {
		r.stopPulse()
		return nil
	}
	if err := r.emitPlaceholderByKey(ctx, "thinking_pulse"); err != nil {
		return err
	}
	if r.pulseTimer != nil {
		r.pulseTimer.Reset(r.pulseInterval)
	}
	return nil
}

func (r *turnRun) emitPlaceholder(ctx context.Context, toolName string, defs []tools.ToolDef) error {
	const defaultKey = "checking_info"
	key := defaultKey
	for _, def := range defs {
		if def.Name == toolName {
			key = cmp.Or(def.Placeholder, defaultKey)
			break
		}
	}
	return r.emitPlaceholderByKey(ctx, key)
}

func (r *turnRun) emitPlaceholderByKey(ctx context.Context, key string) error {
	const defaultKey = "checking_info"
	if r.emittedText {
		return nil
	}
	if key == "thinking_pulse" {
		return r.emitAudio(ctx, TurnEvent{Kind: EventPlaceholder, PlaceholderKey: key})
	}
	if key == "thinking" {
		if r.audit.PlaceholderKey != "" || r.emittedAudio {
			return nil
		}
	} else if r.emittedToolPlaceholder || (r.audit.PlaceholderKey != "" && r.audit.PlaceholderKey != "thinking") {
		return nil
	}
	r.thinkingCh = nil
	phrase, ok := r.engine.sp.PlaceholderText(key)
	if (!ok || phrase == "") && key != defaultKey {
		key = defaultKey
		phrase, ok = r.engine.sp.PlaceholderText(key)
	}
	if !ok || phrase == "" {
		return nil
	}
	if err := r.emitAudio(ctx, TurnEvent{Kind: EventPlaceholder, PlaceholderKey: key, Text: phrase}); err != nil {
		return err
	}
	if r.audit.PlaceholderKey == "" {
		r.audit.PlaceholderKey = key
	}
	if key != "thinking" {
		r.emittedToolPlaceholder = true
	}
	return nil
}

func remapRoomScope(targets []domain.ScopeTarget, oldRoom, newRoom string) []domain.ScopeTarget {
	if len(targets) == 0 || oldRoom == newRoom {
		return targets
	}
	out := make([]domain.ScopeTarget, len(targets))
	for i, t := range targets {
		if t.Scope == domain.ScopeRoom && t.OwnerID == oldRoom {
			t.OwnerID = newRoom
		}
		out[i] = t
	}
	return out
}
