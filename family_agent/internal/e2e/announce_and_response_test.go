package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/config"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/homebus"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/tools"
)

func hasToolDef(defs []tools.ToolDef, name string) bool {
	return slices.ContainsFunc(defs, func(d tools.ToolDef) bool { return d.Name == name })
}

func waitAnnouncements(t *testing.T, a *fakeAnnouncer, want int) []recordedAnnouncement {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := a.Recorded(); len(got) >= want {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d announcements, got %+v", want, a.Recorded())
	return nil
}

func TestApprovedScriptReturnResponseAndSupervisorAdapter(t *testing.T) {
	h := newTestHub(t, hubOptions{configure: func(cfg *config.Bundle) {
		s := cfg.HAPolicy.ApprovedScripts[coverScript]
		s.ReturnResponse = true
		cfg.HAPolicy.ApprovedScripts[coverScript] = s
	}})
	h.home.SetServiceResponse("script.interlock_execute", json.RawMessage(`{"status":"rejected","reason":"manual_curtain"}`))
	res, _, _ := h.executeAudited(t, study, adult, tools.ToolCall{
		CallID:    "c-resp",
		Name:      "ha_run_approved_script",
		Arguments: json.RawMessage(`{"script_name":"operate_interlocked_cover","arguments":{"subject_key":"window_study_main","action":"close"}}`),
	})

	if res.IsError || res.Denied {
		t.Fatalf("expected script response success, got %+v", res)
	}
	if !strings.Contains(res.Output, `"manual_curtain"`) {
		t.Fatalf("expected script response payload in output, got %s", res.Output)
	}

	// return_response=false remains plain {"ok":true}.
	hOff := newTestHub(t, hubOptions{configure: func(cfg *config.Bundle) {
		sc := cfg.HAPolicy.ApprovedScripts[coverScript]
		sc.ReturnResponse = false
		cfg.HAPolicy.ApprovedScripts[coverScript] = sc
	}})
	hOff.home.SetServiceResponse("script.interlock_execute", json.RawMessage(`{"ignored":true}`))
	rOff, _, _ := hOff.executeAudited(t, study, adult, tools.ToolCall{
		CallID:    "c-plain",
		Name:      "ha_run_approved_script",
		Arguments: json.RawMessage(`{"script_name":"operate_interlocked_cover","arguments":{"subject_key":"window_study_main","action":"close"}}`),
	})

	if rOff.Output != `{"ok":true}` {
		t.Fatalf("expected plain ok without return_response, got %s", rOff.Output)
	}

	// SupervisorBus HTTP adapter sends ?return_response and enforces 16 KiB cap.
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/big") {
			_, _ = w.Write([]byte(`{"service_response":"` + strings.Repeat("x", 17*1024) + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"changed_states":[],"service_response":{"forecast":[1,2]}}`))
	}))
	defer srv.Close()

	bus := homebus.NewSupervisorBus(srv.URL, "tok", srv.Client())
	raw, err := bus.CallServiceWithResponse(context.Background(), homebus.ServiceCall{Domain: "script", Service: "ok"})
	if err != nil {
		t.Fatalf("CallServiceWithResponse failed: %v", err)
	}
	if gotQuery != "return_response" || string(raw) != `{"forecast":[1,2]}` {
		t.Fatalf("query=%q raw=%s", gotQuery, raw)
	}
	if _, err := bus.CallServiceWithResponse(context.Background(), homebus.ServiceCall{Domain: "script", Service: "big"}); err == nil {
		t.Fatal("expected oversized service_response error")
	}
}

func TestAnnounceNowRoutingQuietHoursAndGuards(t *testing.T) {
	quietAt := time.Date(2026, 12, 19, 23, 0, 0, 0, time.UTC)
	h := newTestHub(t, hubOptions{configure: func(cfg *config.Bundle) {
		cfg.Hub.Household.Timezone = "UTC"
		for i := range cfg.Nodes.Nodes {
			if cfg.Nodes.Nodes[i].NodeID == sofa {
				cfg.Nodes.Nodes[i].QuietHours = config.QuietWindowConfig{Start: "22:00", End: "07:00", VolumePct: 25}

			}
		}
	}})
	h.nodes.SetClock(func() time.Time { return quietAt })
	h.scheduler.SetClock(func() time.Time { return quietAt })
	for _, n := range h.cfg.Nodes.Nodes {
		h.nodes.SetNodeOnline(n.NodeID, n.NodeID == study || n.NodeID == sofa)
	}
	h.home.SetSnapshot(&homebus.HomeSnapshot{
		Areas: []homebus.AreaInfo{
			{AreaID: "living_room", Name: "Living Room", Aliases: []string{"lounge"}},
			{AreaID: "study", Name: "Study"},
			{AreaID: "kids_room", Name: "Kids Room"},
		},
	})

	studyNode, adultSpeaker := h.actor(t, study, adult, "")
	_, childSpeaker := h.actor(t, study, child, "")
	_, guestSpeaker := h.actor(t, study, "", "")

	// Only unrestricted roles see announce_now.
	if !hasToolDef(h.registry.Definitions(studyNode, adultSpeaker.Policy), "announce_now") {
		t.Fatal("expected adult to see announce_now")
	}
	if hasToolDef(h.registry.Definitions(studyNode, childSpeaker.Policy), "announce_now") {
		t.Fatal("child must not see announce_now")
	}
	if hasToolDef(h.registry.Definitions(studyNode, guestSpeaker.Policy), "announce_now") {
		t.Fatal("unenrolled guest must not see announce_now")
	}

	// Child, guest, and private turns are denied.
	for name, tc := range map[string]struct {
		ctx     context.Context
		speaker domain.SpeakerContext
	}{
		"child":   {h.ctx, childSpeaker},
		"guest":   {h.ctx, guestSpeaker},
		"private": {tools.WithPrivateTurnFloor(h.ctx), adultSpeaker},
	} {
		r := h.registry.Execute(tc.ctx, studyNode, tc.speaker, tools.ToolCall{
			CallID: "deny-" + name, Name: "announce_now",
			Arguments: json.RawMessage(`{"target_scope":"room","room":"lounge","message":"hi"}`),
		})
		if !r.Denied {
			t.Fatalf("%s: expected deny, got %+v", name, r)
		}
	}

	// Room matched by HA alias dispatches asynchronously and honors quiet_hours (25%).
	r1 := h.registry.Execute(h.ctx, studyNode, adultSpeaker, tools.ToolCall{
		CallID: "a-1", Name: "announce_now",
		Arguments: json.RawMessage(`{"target_scope":"room","room":"lounge","message":"Dinner is ready"}`),
	})
	if r1.IsError || !strings.Contains(r1.Output, `"ok":true`) {
		t.Fatalf("room announce failed: %+v", r1)
	}
	got := waitAnnouncements(t, h.announcer, 1)
	if got[0].NodeID != sofa || got[0].VolumePct != 25 || got[0].Message != "Dinner is ready" {
		t.Fatalf("unexpected announcement: %+v", got[0])
	}

	// Household urgent excludes calling node (study) and overrides quiet hours (100%).
	r2 := h.registry.Execute(h.ctx, studyNode, adultSpeaker, tools.ToolCall{
		CallID: "a-2", Name: "announce_now",
		Arguments: json.RawMessage(`{"target_scope":"household","message":"Check the front door","priority":"urgent"}`),
	})
	if r2.IsError || !strings.Contains(r2.Output, `"ok":true`) {
		t.Fatalf("household announce failed: %+v", r2)
	}
	got = waitAnnouncements(t, h.announcer, 2)
	if got[1].NodeID != sofa || got[1].VolumePct != 100 {
		t.Fatalf("unexpected household announcement: %+v", got[1])
	}

	// Same room and offline room return ok:false without dispatching.
	rSame := h.registry.Execute(h.ctx, studyNode, adultSpeaker, tools.ToolCall{
		CallID: "a-same", Name: "announce_now",
		Arguments: json.RawMessage(`{"target_scope":"room","room":"study","message":"Echo"}`),
	})
	if !strings.Contains(rSame.Output, `"ok":false`) {
		t.Fatalf("expected ok:false for same room, got %s", rSame.Output)
	}
	rOff := h.registry.Execute(h.ctx, studyNode, adultSpeaker, tools.ToolCall{
		CallID: "a-off", Name: "announce_now",
		Arguments: json.RawMessage(`{"target_scope":"room","room":"kids_room","message":"Bedtime"}`),
	})
	if !strings.Contains(rOff.Output, `"ok":false`) {
		t.Fatalf("expected ok:false for offline room, got %s", rOff.Output)
	}
	time.Sleep(50 * time.Millisecond)
	if len(h.announcer.Recorded()) != 2 {
		t.Fatalf("unexpected extra announcements: %+v", h.announcer.Recorded())
	}

	// Adult restricted from whole-home announcements is denied household scope.
	hNoHH := newTestHub(t, hubOptions{configure: func(cfg *config.Bundle) {
		ov := cfg.HAPolicy.RoleOverrides[domain.RoleAdult]
		ov.AllowWholeHomeAnnouncements = false
		cfg.HAPolicy.RoleOverrides[domain.RoleAdult] = ov
	}})
	hNoHH.nodes.SetNodeOnline(study, true)
	hNoHH.nodes.SetNodeOnline(sofa, true)
	n2, s2 := hNoHH.actor(t, study, adult, "")
	rDenyHH := hNoHH.registry.Execute(hNoHH.ctx, n2, s2, tools.ToolCall{
		CallID: "a-nohh", Name: "announce_now",
		Arguments: json.RawMessage(`{"target_scope":"household","message":"All"}`),
	})
	if !rDenyHH.Denied || rDenyHH.RuleID != "deny.whole_home_announcement_not_allowed" {
		t.Fatalf("expected whole-home deny, got %+v", rDenyHH)
	}
}
