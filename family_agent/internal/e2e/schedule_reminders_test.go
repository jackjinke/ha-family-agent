package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/llm"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/scheduler"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/tools"
)

const (
	adultPhone      = "notify.mobile_app_adult_1"
	otherAdultPhone = "notify.mobile_app_adult_2"
	adultTracker    = "person.example_adult_1"
	otherTracker    = "person.example_adult_2"
)

func withReminderBindings(cfg *config.Bundle) {
	for i := range cfg.Members.Members {
		m := &cfg.Members.Members[i]
		switch m.MemberID {
		case adult:
			m.RoomPresenceEntity, m.FallbackNotifyService = adultTracker, adultPhone
		case otherAdult:
			m.RoomPresenceEntity, m.FallbackNotifyService = otherTracker, otherAdultPhone
		case senior:
			m.FallbackNotifyService = "notify.notify" // a group, not a bound phone
		case child:
			m.FallbackNotifyService = "notify.mobile_app_child_1"
		}
	}
}

func reminderArgs(title, message string, at time.Time, extra string) string {
	return fmt.Sprintf(`{"kind":"one_shot","title":%q,"message":%q,"trigger_at":%q%s}`, title, message, at.Format(time.RFC3339), extra)
}

func scheduleCall(t *testing.T, h *testHub, nodeID, member, transcript, name, args string, continuation bool) tools.ToolResult {
	t.Helper()
	node, speaker := h.actor(t, nodeID, member, "")
	return h.registry.Execute(tools.WithScheduleRequest(h.ctx, transcript, continuation), node, speaker, tools.ToolCall{Name: name, Arguments: json.RawMessage(args)})
}

func createdReminder(t *testing.T, result tools.ToolResult) int64 {
	t.Helper()
	if result.IsError || result.Denied {
		t.Fatalf("schedule creation failed: %+v", result)
	}
	var out struct{ ID int64 }
	must(t, json.Unmarshal([]byte(result.Output), &out))
	if out.ID == 0 {
		t.Fatalf("missing persisted schedule ID: %+v", result)
	}
	return out.ID
}

func scheduleStatus(t *testing.T, h *testHub, id int64) string {
	t.Helper()
	return sqlValue[string](t, h, `SELECT status FROM schedules WHERE id = ?`, id)
}

func TestPersonalReminderRoutingAndOwnership(t *testing.T) {
	const selfTitle, selfMessage = "Collect the example parcel", "Collect the parcel from the counter."
	const namedTitle, namedMessage = "Review the example form", "Review the form before dinner."
	base := time.Date(2026, time.January, 12, 4, 0, 0, 0, time.UTC)
	due := base.Add(time.Minute)
	results := acceptanceArtifact(t, map[string]any{"due": due, "members": []string{adult, otherAdult}, "personal_titles": []string{selfTitle, namedTitle}})
	h := newTestHub(t, hubOptions{configure: withReminderBindings, rounds: []llm.ScriptedRound{
		toolRound(callItem("personal", "schedule_create", reminderArgs(selfTitle, selfMessage, due, ""))), textRound("The reminder is set."),
	}})
	now := base
	h.scheduler.SetClock(func() time.Time { return now })
	h.nodes.SetClock(func() time.Time { return now })
	// Proven presence in a speakable room must not divert the default delivery.
	h.entity(adultTracker, "", "study", false)
	self := h.observeScheduleConfirmation(t, h.directInput(t, study, adult, "Remind me in one minute to collect the parcel.", ""), selfTitle, selfMessage, "The reminder is set.")
	create := func(nodeID, member, request, title, message string, at time.Time, extra string, continuation bool) tools.ToolResult {
		t.Helper()
		return scheduleCall(t, h, nodeID, member, request, "schedule_create", reminderArgs(title, message, at, extra), continuation)
	}
	named := createdReminder(t, create(sofa, adult, "Remind Adult Two to review the form before dinner.", namedTitle, namedMessage, due, `,"recipient_name":"Adult Two"`, false))
	other := createdReminder(t, create(sofa, otherAdult, "明天下午三点提醒我取快递", "Other member's private parcel", "Collect the other parcel.", due.Add(time.Hour), "", false))
	continued := createdReminder(t, create(sofa, otherAdult, "明天下午三点", "Other member's clarified time", "Meet the courier.", due.Add(time.Hour), "", true))
	for _, request := range []struct {
		node, member, utterance, extra string
		continuation                  bool
	}{
		{sofa, adult, "Remind me to collect the parcel.", `,"target_scope":"node"`, false},
		{sofa, adult, "Remind me to collect the parcel.", `,"recipient_name":"Adult Two"`, false},
		{sofa, adult, "Remind me to collect the parcel.", `,"target_id":"adult_2"`, false},
		{sofa, adult, "Remind me to collect the parcel.", `,"notify_service":"notify.notify"`, false},
		{sofa, adult, "Remind Adult Two Smith to collect the parcel.", `,"recipient_name":"Adult Two"`, false},
		{sofa, adult, "Remind Adult Two and Adult Three to collect the parcel.", `,"recipient_name":"Adult Two"`, false},
		{sofa, adult, "Remind Adult Two to collect the parcel.", `,"recipient_name":"Adult One"`, false},
		{sofa, "", "Remind me to collect the parcel.", "", false},
		{sofa, "", "提醒大家吃饭", "", false},
		{kids, child, "提醒我取快递", "", false},
		{kids, child, "Remind Adult Two to collect the parcel.", "", false},
		{sofa, senior, "帮我设置一个提醒", "", false},
		{sofa, adult, "at 3 pm", "", false},
		{sofa, adult, "at 3 pm", `,"target_scope":"room"`, true},
	} {
		got := create(request.node, request.member, request.utterance, "Blocked test reminder", "Do not deliver.", due, request.extra, request.continuation)
		if !got.Denied || !got.IsError {
			t.Fatalf("unexpected reminder authorization for %+v: %+v", request, got)
		}
	}
	profile, ambiguous := h.actor(t, sofa, adult, "")
	ambiguous.Kind = domain.IdentityAmbiguous // Stale member data must never restore authority.
	call := tools.ToolCall{Name: "schedule_create", Arguments: json.RawMessage(reminderArgs("Blocked ambiguous author", "Do not deliver.", due, ""))}
	if got := h.registry.Execute(tools.WithScheduleRequest(h.ctx, "Remind me at noon.", false), profile, ambiguous, call); !got.Denied {
		t.Fatalf("ambiguous speaker could schedule a private reminder: %+v", got)
	}
	if got := sqlValue[int](t, h, `SELECT count(*) FROM schedules`); got != 4 {
		t.Fatalf("denied requests persisted schedules: got %d, want 4", got)
	}
	list := func(nodeID, member string) (tools.ToolResult, []int64) {
		t.Helper()
		got := scheduleCall(t, h, nodeID, member, "List my reminders.", "schedule_list", `{}`, false)
		if got.IsError {
			t.Fatalf("list reminders: %+v", got)
		}
		var rows []struct{ ID int64 }
		must(t, json.Unmarshal([]byte(got.Output), &rows))
		ids := make([]int64, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		return got, ids
	}
	ownList, ownIDs := list(study, adult)
	otherList, otherIDs := list(study, otherAdult)
	public, publicIDs := list(sofa, adult)
	guest, guestIDs := list(sofa, "")
	if !slices.Equal(ownIDs, []int64{self, named}) || !slices.Equal(otherIDs, []int64{other, continued}) ||
		len(publicIDs) != 0 || len(guestIDs) != 0 || !ownList.TouchedPrivate || !otherList.TouchedPrivate || public.TouchedPrivate || guest.TouchedPrivate ||
		strings.Contains(otherList.Output, namedMessage) || strings.Contains(ownList.Output, "Collect the other parcel.") {
		t.Fatalf("private list visibility: own=%+v other=%+v public=%+v guest=%+v", ownList, otherList, public, guest)
	}
	cancel := func(nodeID, member, args string, want int) {
		t.Helper()
		got := scheduleCall(t, h, nodeID, member, "Cancel my reminder.", "schedule_cancel", args, false)
		if got.IsError || got.Output != fmt.Sprintf(`{"cancelled":%d}`, want) {
			t.Fatalf("cancel %s as %s: %+v, want %d", args, member, got, want)
		}
	}
	cancel(study, otherAdult, fmt.Sprintf(`{"id":%d}`, self), 0)
	cancel(study, otherAdult, `{"title_contains":"example form"}`, 0)
	cancel(sofa, otherAdult, fmt.Sprintf(`{"id":%d}`, other), 0)
	cancel(study, otherAdult, fmt.Sprintf(`{"id":%d}`, other), 1)
	cancel(study, otherAdult, `{"title_contains":"clarified time"}`, 1)

	now = due.Add(12 * time.Minute) // A private reminder is not an expired spoken timer.
	_, err := h.db.SQL().ExecContext(h.ctx, `UPDATE members SET fallback_notify_service = ? WHERE member_id = 'adult_3'`, otherAdultPhone)
	must(t, err)
	if err := h.scheduler.Tick(h.ctx); !errors.Is(err, scheduler.ErrMemberPhoneUnavailable) {
		t.Fatalf("a now-shared phone binding did not fail closed: %v", err)
	}
	want := []homebus.Notification{
		{Service: "mobile_app_adult_1", Title: selfTitle, Message: selfMessage},
		{Service: "mobile_app_adult_2", Title: namedTitle, Message: namedMessage},
	}
	if got := h.home.RecordedNotifications(); !slices.Equal(got, want[:1]) || scheduleStatus(t, h, named) != "active" {
		t.Fatalf("the other recipient's missing binding affected delivery or lost a retry: %v", got)
	}
	_, err = h.db.SQL().ExecContext(h.ctx, `UPDATE members SET fallback_notify_service = NULL WHERE member_id = 'adult_3'`)
	must(t, err)
	now = now.Add(5 * time.Minute)
	must(t, h.scheduler.Tick(h.ctx))
	got := h.home.RecordedNotifications()
	results["notifications"] = got
	if !slices.Equal(got, want) || len(h.home.RecordedAnnouncements()) != 0 || scheduleStatus(t, h, other) != "cancelled" {
		t.Fatalf("personal deliveries = %v, announcements = %v; want %v and no announcements", got, h.home.RecordedAnnouncements(), want)
	}
	must(t, h.scheduler.Tick(h.ctx))
	if !slices.Equal(h.home.RecordedNotifications(), want) {
		t.Fatal("a completed personal one-shot was sent again")
	}

	for _, spatial := range []struct{ member, node, utterance, scope, target string }{
		{adult, sofa, "Remind me here to check the oven.", "node", sofa},
		{adult, sofa, "Remind me in this room to check the oven.", "room", "living_room"},
		{adult, sofa, "Announce in the study that food is ready.", "room", "study"},
		{adult, sofa, "提醒大家吃饭", "household", "household"},
		{child, kids, "帮我设个计时器", "node", kids},
		{"", sofa, "Set a timer for one minute.", "node", sofa},
	} {
		id := createdReminder(t, create(spatial.node, spatial.member, spatial.utterance, "Shared test timer", "Time to check.", now.Add(time.Minute), "", false))
		if got := sqlValue[string](t, h, `SELECT target_scope || ':' || target_id FROM schedules WHERE id = ?`, id); got != spatial.scope+":"+spatial.target {
			t.Fatalf("%q routed to %q instead of %s:%s", spatial.utterance, got, spatial.scope, spatial.target)
		}
	}
}

type reminderTestBus struct {
	homebus.Bus
	failNotification atomic.Bool
}

func (b *reminderTestBus) Notify(ctx context.Context, service, title, message string) error {
	if b.failNotification.Load() {
		return errors.New("test phone delivery failed")
	}
	return b.Bus.Notify(ctx, service, title, message)
}

func TestMemberReturnReminderUsesLiveBoundTransitions(t *testing.T) {
	base := time.Date(2026, time.January, 12, 4, 0, 0, 0, time.UTC)
	results := acceptanceArtifact(t, map[string]any{"member_tracker": adultTracker, "other_tracker": otherTracker, "initially_home": true, "retry_delay_minutes": 5})
	h := newTestHub(t, hubOptions{configure: withReminderBindings})
	phone := &reminderTestBus{Bus: h.home}
	phone.failNotification.Store(true)
	h.scheduler = scheduler.NewSQLiteEngine(h.db, h.nodes, phone, h.voice, h.tz)
	h.registry = tools.NewDefaultRegistry(h.db, h.guard, phone, h.memory, h.scheduler, h.tz, nil)
	var elapsed atomic.Int64
	h.scheduler.SetClock(func() time.Time { return base.Add(time.Duration(elapsed.Load())) })
	advance := func(d time.Duration) time.Time { elapsed.Store(int64(d)); return base.Add(d) }
	setState := func(entity, state string, at time.Time) {
		h.home.SetEntity(homebus.EntityState{EntityID: entity, State: state, LastChanged: at}, false)
	}
	emit := func(entity, from, to string, at time.Time) {
		h.home.EmitEvent(homebus.Event{EventType: "state_changed", EntityID: entity, OldState: from, NewState: to, StateChangedAt: at})
	}
	setState(adultTracker, "home", base.Add(-time.Minute))
	const title = "Private return-home parcel"
	const returnedArgs = `{"kind":"member_return","title":"Private return-home parcel","message":"Check your doorstep."}`
	create := func() int64 {
		t.Helper()
		return createdReminder(t, scheduleCall(t, h, sofa, adult, "等我回家提醒我查门口的包裹", "schedule_create", returnedArgs, false))
	}
	first := create()
	for _, attack := range []struct{ utterance, args, member string }{
		{"Remind me when I get home.", `{"kind":"member_return","title":"Spoof","message":"Spoof","event_rule":{"entity_id":"person.example_adult_2","to_state":"home"}}`, adult},
		{"Remind Adult Two when I get home.", returnedArgs, adult},
		{"Remind me when I get home.", returnedArgs, ""},
		{"Remind me when I get home.", returnedArgs, "adult_3"},
		{"Announce here when the tracker changes.", `{"kind":"ha_event","title":"Spoof","message":"Spoof","event_rule":{"entity_id":"person.example_adult_2","to_state":"home"}}`, adult},
	} {
		if got := scheduleCall(t, h, sofa, attack.member, attack.utterance, "schedule_create", attack.args, false); !got.Denied {
			t.Fatalf("return-home spoof was accepted: %+v", got)
		}
	}
	management := h.httpServer(t)
	body := readBody(t, request(t, management, http.MethodGet, "/api/v1/schedules", nil, true, false), http.StatusOK)
	if strings.Contains(string(body), title) || strings.Contains(string(body), adultTracker) || strings.Contains(string(body), "Check your doorstep.") {
		t.Fatalf("management schedule list exposed a private reminder: %s", body)
	}

	// A generic HA schedule on the same stream is a deterministic processing
	// barrier for negative cases; there is no time-based wait for non-delivery.
	const markerEntity = "binary_sensor.example_contact"
	marker := h.createSchedule(t, scheduler.ScheduleSpec{Kind: scheduler.ScheduleHAEvent, Title: "Test marker", Message: "Marker.",
		EventRule: &scheduler.EventRule{EntityID: markerEntity, FromState: "off", ToState: "on"}, Target: domain.TargetSpec{Scope: "node", TargetID: sofa}})
	h.startScheduler(t)
	barrier := func(at time.Time) {
		t.Helper()
		emit(markerEntity, "off", "on", at)
		eventually(t, func() bool {
			return sqlValue[int](t, h, `SELECT count(*) FROM schedules WHERE id = ? AND julianday(last_run_at) = julianday(?)`, marker, at.Format(time.RFC3339)) == 1
		}, "HA event processing barrier")
	}
	at := advance(time.Minute)
	setState(otherTracker, "home", at)
	emit(otherTracker, "not_home", "home", at)
	emit(adultTracker, "not_home", "home", at) // forged event: live state has an older timestamp
	barrier(at)
	at = advance(90 * time.Second)
	setState(adultTracker, "home", at)
	emit(adultTracker, "home", "home", at)
	emit(adultTracker, "unavailable", "home", at)
	emit(adultTracker, "", "home", at)
	barrier(at)
	if status := scheduleStatus(t, h, first); status != "active" || sqlValue[int](t, h, `SELECT next_run_at IS NULL FROM schedules WHERE id = ?`, first) != 1 || len(h.home.RecordedNotifications()) != 0 {
		t.Fatalf("a stale, forged, or cross-member transition armed the reminder: status=%s", status)
	}
	at = advance(2 * time.Minute)
	setState(adultTracker, "home", at)
	emit(adultTracker, "not_home", "home", at)
	emit(adultTracker, "not_home", "home", at)
	barrier(at)
	if got := h.nextRun(t, first); !got.Equal(at.Add(5*time.Minute)) || scheduleStatus(t, h, first) != "active" {
		t.Fatalf("failed phone delivery was not persisted for retry: %s", got)
	}
	advance(7 * time.Minute)
	phone.failNotification.Store(false)
	must(t, h.scheduler.Tick(h.ctx))
	if scheduleStatus(t, h, first) != "fired" || len(h.home.RecordedNotifications()) != 1 {
		t.Fatalf("return retry did not deliver a single notification: %+v", h.home.RecordedNotifications())
	}
	second := create()
	later := advance(8 * time.Minute)
	emit(adultTracker, "not_home", "home", at) // same event with a newer receipt time
	barrier(later)
	if scheduleStatus(t, h, second) != "active" || len(h.home.RecordedNotifications()) != 1 {
		t.Fatal("a replayed transition consumed a newly created reminder")
	}
	later = advance(9 * time.Minute)
	setState(adultTracker, "home", later)
	emit(adultTracker, "work", "home", later) // named HA zones are valid away states
	emit(adultTracker, "work", "home", later)
	barrier(later)
	got := h.home.RecordedNotifications()
	want := homebus.Notification{Service: "mobile_app_adult_1", Title: title, Message: "Check your doorstep."}
	results["notifications"] = got
	if !slices.Equal(got, []homebus.Notification{want, want}) || scheduleStatus(t, h, second) != "fired" {
		t.Fatalf("bound home transitions did not each fire once: %+v", got)
	}
	for _, ann := range h.home.RecordedAnnouncements() {
		if ann.Message != "Marker." {
			t.Fatalf("return home reminder leaked to a speaker: %+v", ann)
		}
	}
}

func TestScheduleMigrationPreservesLegacyPrivateReminders(t *testing.T) {
	now := time.Date(2026, time.January, 12, 4, 0, 0, 0, time.UTC)
	results := acceptanceArtifact(t, map[string]any{"legacy_owners": []string{adult, otherAdult}, "ids": []int{7, 8}, "due": now})
	h := newTestHub(t, hubOptions{configure: withReminderBindings})
	// Recreate the persisted schedule shape from a release before phone reminders.
	_, err := h.db.SQL().ExecContext(h.ctx, `DROP TABLE schedules;
		CREATE TABLE schedules (
			id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL CHECK (kind IN ('one_shot','cron','ha_event')),
			title TEXT NOT NULL, message TEXT NOT NULL, trigger_at TEXT, cron_expr TEXT, event_rule_json TEXT,
			target_scope TEXT NOT NULL CHECK (target_scope IN ('node','room','household','member_presence')),
			target_id TEXT NOT NULL, priority TEXT NOT NULL DEFAULT 'normal',
			created_by TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'active',
			next_run_at TEXT, last_run_at TEXT, created_at TEXT NOT NULL
		);
		CREATE INDEX idx_schedules_due ON schedules(status, next_run_at);
		PRAGMA user_version = 0;`)
	must(t, err)
	due := now.Add(-time.Second).Format(time.RFC3339Nano)
	_, err = h.db.SQL().ExecContext(h.ctx, `INSERT INTO schedules (id,kind,title,message,trigger_at,target_scope,target_id,created_by,next_run_at,created_at)
		VALUES (7,'one_shot','Legacy self','Legacy private announcement',?,'member_presence',?,?,?,?),
		       (8,'one_shot','Legacy mismatched','Never redirect this',?,'member_presence',?,?,?,?)`,
		due, adult, adult, due, due, due, otherAdult, adult, due, due)
	must(t, err)
	_, err = h.db.SQL().ExecContext(h.ctx, `UPDATE sqlite_sequence SET seq = 20 WHERE name = 'schedules'`)
	must(t, err)
	h.restartScheduler(t, func() time.Time { return now })
	h.entity(adultTracker, "", "study", false)
	h.entity(otherTracker, "", "study", false)
	must(t, h.scheduler.Tick(h.ctx))
	h.expectAnnouncement(t, study, 0, "Legacy private announcement", 100)
	if len(h.home.RecordedNotifications()) != 0 || scheduleStatus(t, h, 7) != "fired" || scheduleStatus(t, h, 8) != "active" {
		t.Fatalf("legacy private routes were lost, redirected, or disclosed: %#v", h.home.RecordedNotifications())
	}
	if got := sqlValue[string](t, h, `SELECT target_id FROM schedules WHERE id = 8`); got != otherAdult {
		t.Fatalf("historical destination changed to %q", got)
	}
	id := h.createSchedule(t, scheduler.ScheduleSpec{
		Kind: scheduler.ScheduleOneShot, Title: "Migrated phone reminder", Message: "A new phone reminder.", TriggerAt: &now,
		Target: domain.TargetSpec{Scope: scheduler.MemberPhoneScope, TargetID: adult},
	})
	results["next_id"] = id
	if id != 21 {
		t.Fatalf("schedule migration reused a previously allocated ID: got %d, want 21", id)
	}
}
