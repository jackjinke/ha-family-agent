package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackjinke/ha-family-agent/family_agent/internal/domain"
	"github.com/jackjinke/ha-family-agent/family_agent/internal/identity"
)

func testVoiceprintCommand(model, response string) *identity.CommandONNXEmbedder {
	return identity.NewCommandONNXEmbedder(model, "/bin/sh", "-c", `cat >/dev/null; printf '%s' "$1"`, "voiceprint-fixture", response)
}

func enrollProviderSample(t *testing.T, handler http.Handler, member string, pcm []byte, status int) identity.VoiceprintRecord {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/members/"+member+"/voiceprints", bytes.NewReader(pcm))
	req.Header.Set("Authorization", "Bearer "+bridgeToken)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	var rec identity.VoiceprintRecord
	if w.Code != status {
		t.Fatalf("enroll %s: got status %d, want %d: %s", member, w.Code, status, w.Body.String())
	}
	if status == http.StatusCreated {
		must(t, json.Unmarshal(w.Body.Bytes(), &rec))
	}
	return rec
}

func assertUnverifiedVoiceprint(t *testing.T, speaker domain.SpeakerContext, kind domain.IdentityKind) {
	t.Helper()
	if speaker.Kind != kind || speaker.MemberID != "" || speaker.Policy.ToolRole != domain.RoleUnenrolled ||
		speaker.Policy.AllowPrivateMemory || len(speaker.Policy.WriteAuthority.AllowedWriteScopes) != 0 {
		t.Fatalf("unverified probe gained authority: %+v", speaker)
	}
}

func TestVoiceprintProviderModelIsolationAndMargin(t *testing.T) {
	const modelA, modelB = "test-model-a", "test-model-b"
	const adultResponse = `{"embedding":[1,0]}`
	const runnerUp = `{"embedding":[0.96,0.28]}`
	results := writeArtifact(t, "voice enrollment and scoring are model-specific and fail closed on ambiguous speakers", map[string]any{
		"models": []string{modelA, modelB}, "threshold": 0.8, "margin": 0.1,
		"near_competitor_cosine": 0.96, "stranger_cosine": 0,
	})
	h := newTestHub(t)
	server := h.bridge.Handler()
	pcm := synthHarmonicPCM16(16000, 500, []float64{180, 540, 1000})
	room, ok := h.nodes.Profile(study)
	if !ok {
		t.Fatal("missing test node")
	}
	in := identity.IdentityInput{Node: room, AudioPCM16: pcm}
	set := func(model, response string, margin float64) {
		h.identity.SetVoiceprintEmbedder(testVoiceprintCommand(model, response), .8, margin)
	}
	identify := func(member string) {
		t.Helper()
		who := h.identity.Resolve(h.ctx, in)
		if who.Kind != domain.IdentityIdentified || who.MemberID != member || who.Source != "voiceprint" {
			t.Fatalf("expected voice identification of %s, got %+v", member, who)
		}
	}

	enrollProviderSample(t, server, adult, pcm, http.StatusBadRequest)
	set(modelA, adultResponse, .1)
	if rec := enrollProviderSample(t, server, adult, pcm, http.StatusCreated); rec.ModelVersion != modelA || rec.Dim != 2 {
		t.Fatalf("unexpected model A enrollment: %+v", rec)
	}
	enrollProviderSample(t, server, adult, pcm, http.StatusCreated)
	identify(adult) // Duplicate clips of one member are not competing identities.

	set(modelB, adultResponse, .1)
	assertUnverifiedVoiceprint(t, h.identity.Resolve(h.ctx, in), domain.IdentityUnenrolled)
	if rec := enrollProviderSample(t, server, child, pcm, http.StatusCreated); rec.ModelVersion != modelB {
		t.Fatalf("unexpected model B enrollment: %+v", rec)
	}
	identify(child) // Equal-valued embeddings from the old model do not compete.
	set(modelB, `{"embedding":[0,1]}`, .1)
	assertUnverifiedVoiceprint(t, h.identity.Resolve(h.ctx, in), domain.IdentityUnenrolled)
	set(modelB, `{"embedding":[0.77,0.6380439]}`, .1)
	assertUnverifiedVoiceprint(t, h.identity.Resolve(h.ctx, in), domain.IdentityAmbiguous)

	set(modelA, `{"embedding":[1,0,0]}`, .1)
	enrollProviderSample(t, server, child, pcm, http.StatusBadRequest)
	set(modelA, runnerUp, .1)
	enrollProviderSample(t, server, child, pcm, http.StatusCreated)
	set(modelA, adultResponse, .1)
	assertUnverifiedVoiceprint(t, h.identity.Resolve(h.ctx, in), domain.IdentityAmbiguous)
	set(modelA, adultResponse, 0)
	identify(adult) // An explicitly calibrated zero margin permits different scores, not ties.
	enrollProviderSample(t, server, child, pcm, http.StatusCreated)
	assertUnverifiedVoiceprint(t, h.identity.Resolve(h.ctx, in), domain.IdentityAmbiguous)
	results["outcomes"] = []string{"disabled: rejected", "model switch: child", "stranger: unenrolled", "borderline, close runner-up and ties: ambiguous"}
}

func TestVoiceprintProviderRejectsInvalidProcessOutput(t *testing.T) {
	const model = "process-test-v1"
	cases := map[string]string{
		"zero":          `{"embedding":[0,0]}`,
		"nonfinite":     `{"embedding":[1e100,1]}`,
		"null element":  `{"embedding":[null,1]}`,
		"scalar vector": `{"embedding":[1]}`,
		"wrong model":   `{"embedding":[1,0],"model_version":"process-test-v2"}`,
		"trailing data": `{"embedding":[1,0]}{}`,
		"duplicate key": `{"embedding":[1,0],"embedding":[1,0]}`,
	}
	results := writeArtifact(t, "invalid local embedding output cannot enroll or identify a member", cases)
	h := newTestHub(t)
	server := h.bridge.Handler()
	pcm := synthHarmonicPCM16(16000, 500, []float64{180, 540, 1000})
	room, _ := h.nodes.Profile(study)
	in := identity.IdentityInput{Node: room, AudioPCM16: pcm}
	h.identity.SetVoiceprintEmbedder(testVoiceprintCommand(model, `{"embedding":[1,0]}`), .8, .1)
	enrollProviderSample(t, server, adult, pcm, http.StatusCreated)
	for name, output := range cases {
		t.Run(name, func(t *testing.T) {
			h.identity.SetVoiceprintEmbedder(testVoiceprintCommand(model, output), .8, .1)
			enrollProviderSample(t, server, child, pcm, http.StatusBadRequest)
			assertUnverifiedVoiceprint(t, h.identity.Resolve(h.ctx, in), domain.IdentityUnenrolled)
		})
	}
	for _, bad := range []*identity.CommandONNXEmbedder{
		testVoiceprintCommand("", `{"embedding":[1,0]}`),
		testVoiceprintCommand("spectral_mel48_v1", `{"embedding":[1,0]}`),
		testVoiceprintCommand("sherpa-onnx-fixture", `{"embedding":[1,0]}`),
		identity.NewCommandONNXEmbedder(model, "/bin/sh", "-c", `cat >/dev/null; head -c 200000 /dev/zero`),
		identity.NewCommandONNXEmbedder(model, "/bin/sh", "-c", `cat >/dev/null; printf '{"embedding":[1,0]}'; exit 1`),
	} {
		h.identity.SetVoiceprintEmbedder(bad, .8, .1)
		enrollProviderSample(t, server, child, pcm, http.StatusBadRequest)
		assertUnverifiedVoiceprint(t, h.identity.Resolve(h.ctx, in), domain.IdentityUnenrolled)
	}
	ctx, cancel := context.WithTimeout(h.ctx, 100*time.Millisecond)
	defer cancel()
	stall := identity.NewCommandONNXEmbedder(model, "/bin/sh", "-c", `cat >/dev/null; exec sleep 30`)
	if _, err := stall.Embed(ctx, pcm); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline failure from stalled helper, got %v", err)
	}
	records, err := h.identity.ListVoiceprints(h.ctx)
	must(t, err)
	if len(records) != 1 || records[0].MemberID != adult {
		t.Fatalf("failed enrollments were persisted: %+v", records)
	}
	results["outcomes"] = "all invalid probes stayed unenrolled; timeout honored; only valid enrollment persisted"
}

func TestVoiceprintProviderRejectsPartialRoster(t *testing.T) {
	const model = "partial-roster-v1"
	results := writeArtifact(t, "a corrupted candidate cannot disappear from runner-up comparison", []string{"wrong dimension", "wrong SQLite type", "zero energy", "NaN", "infinity", "scan failure"})
	h := newTestHub(t)
	server := h.bridge.Handler()
	pcm := synthHarmonicPCM16(16000, 500, []float64{180, 540, 1000})
	room, _ := h.nodes.Profile(study)
	in := identity.IdentityInput{Node: room, AudioPCM16: pcm}
	h.identity.SetVoiceprintEmbedder(testVoiceprintCommand(model, `{"embedding":[1,0]}`), .8, .1)
	enrollProviderSample(t, server, adult, pcm, http.StatusCreated)
	if who := h.identity.Resolve(h.ctx, in); who.Kind != domain.IdentityIdentified || who.MemberID != adult {
		t.Fatalf("reference enrollment did not identify adult: %+v", who)
	}
	bits := func(a float32) []byte {
		vec := make([]byte, 8)
		binary.LittleEndian.PutUint32(vec, math.Float32bits(a))
		return vec
	}
	for name, blob := range map[string]any{
		"wrong dimension": []byte{0, 0, 0, 0}, "wrong SQLite type": "abcdefgh",
		"zero energy": bits(0), "NaN": bits(float32(math.NaN())), "infinity": bits(float32(math.Inf(1))),
	} {
		t.Run(name, func(t *testing.T) {
			row, err := h.db.SQL().ExecContext(h.ctx, `INSERT INTO member_voiceprints (member_id, model_version, embedding, created_at)
				VALUES (?, ?, ?, '2020-01-01T00:00:00Z')`, child, model, blob)
			must(t, err)
			id, err := row.LastInsertId()
			must(t, err)
			t.Cleanup(func() {
				_, err := h.identity.DeleteVoiceprint(h.ctx, id)
				must(t, err)
			})
			assertUnverifiedVoiceprint(t, h.identity.Resolve(h.ctx, in), domain.IdentityUnenrolled)
		})
	}
	h.identity.SetVoiceprintEmbedder(testVoiceprintCommand(model, `{"embedding":[0,1]}`), .8, .1)
	enrollProviderSample(t, server, child, pcm, http.StatusCreated)
	h.identity.SetVoiceprintEmbedder(testVoiceprintCommand(model, `{"embedding":[1,0]}`), .8, .1)
	_, err := h.db.SQL().ExecContext(h.ctx, `UPDATE members SET vad_silence_ms = 'bad' WHERE member_id = ?`, child)
	must(t, err)
	assertUnverifiedVoiceprint(t, h.identity.Resolve(h.ctx, in), domain.IdentityUnenrolled)
	results["outcome"] = "a valid adult enrollment remained unverified with each type of corrupt active candidate"
}

func TestVoiceprintCommandDaemonReuseAndTranscribe(t *testing.T) {
	const model = "daemon-test-v1"
	const asrModel = "asr-test-v1"
	script := `
while IFS= read -r line; do
  case "$line" in
    *'"op":"transcribe"'*) printf '{"text":"hello agent","model_version":"%s"}\n' "$2" ;;
    *) printf '{"embedding":[1,0],"model_version":"%s"}\n' "$1" ;;
  esac
done
`
	emb := identity.NewCommandONNXEmbedder(model, "/bin/sh", "-c", script, "daemon-fixture", model, asrModel, "--daemon")
	defer emb.Close()
	pcm := synthHarmonicPCM16(16000, 1200, []float64{220, 440})
	for range 2 {
		vec, err := emb.Embed(h_ctx(t), pcm)
		must(t, err)
		if len(vec) != 2 || vec[0] != 1 {
			t.Fatalf("unexpected daemon embedding: %v", vec)
		}
	}
	txt, err := emb.Transcribe(h_ctx(t), pcm, asrModel)
	must(t, err)
	if txt != "hello agent" {
		t.Fatalf("unexpected daemon transcript: %q", txt)
	}
	if _, err := emb.Transcribe(h_ctx(t), pcm, "wrong-asr-v1"); err == nil {
		t.Fatalf("expected version mismatch error from daemon transcribe")
	}
}

func TestVoiceprintCommandDaemonSurvivesColdStartAndShortTimeout(t *testing.T) {
	const model = "daemon-test-v1"
	const asrModel = "asr-test-v1"
	startCountFile := filepath.Join(t.TempDir(), "starts")
	// Simulate slow model initialization (220ms before answering ping), then one slow
	// transcribe (200ms) followed by a fast transcribe (0ms). Short caller deadlines
	// must fail promptly without killing the daemon or desynchronizing subsequent reads.
	script := `
printf 'x' >> "$3"
sleep 0.22
count=0
while IFS= read -r line; do
  case "$line" in
    *'"op":"ping"'*)
      printf '{"ok":true,"model_version":"%s"}\n' "$1"
      ;;
    *'"op":"transcribe"'*)
      count=$((count + 1))
      if [ "$count" -eq 1 ]; then
        sleep 0.20
        printf '{"text":"first slow","model_version":"%s"}\n' "$2"
      else
        printf '{"text":"second fast","model_version":"%s"}\n' "$2"
      fi
      ;;
    *)
      printf '{"embedding":[1,0],"model_version":"%s"}\n' "$1"
      ;;
  esac
done
`
	emb := identity.NewCommandONNXEmbedder(model, "/bin/sh", "-c", script, "daemon-fixture", model, asrModel, startCountFile, "--daemon")
	defer emb.Close()
	emb.Warmup()

	pcm := synthHarmonicPCM16(16000, 1200, []float64{220, 440})

	// 1. Short caller timeout during cold startup must return DeadlineExceeded without killing startup.
	shortCtx, cancel1 := context.WithTimeout(context.Background(), 60*time.Millisecond)
	_, err := emb.Transcribe(shortCtx, pcm, asrModel)
	cancel1()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded during cold startup, got %v", err)
	}

	// Wait for initial warm-up to finish, then trigger a brief inference overrun (200ms > 60ms caller timeout).
	time.Sleep(240 * time.Millisecond)
	overrunCtx, cancel2 := context.WithTimeout(context.Background(), 60*time.Millisecond)
	_, err = emb.Transcribe(overrunCtx, pcm, asrModel)
	cancel2()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on slow inference, got %v", err)
	}

	// 2. Subsequent call must reuse the same live daemon and receive its own response (no stale "first slow").
	txt, err := emb.Transcribe(h_ctx(t), pcm, asrModel)
	must(t, err)
	if txt != "second fast" {
		t.Fatalf("expected synchronized second response, got %q", txt)
	}

	starts, err := os.ReadFile(startCountFile)
	must(t, err)
	if len(starts) != 1 {
		t.Fatalf("expected daemon to start exactly once across short caller timeouts, started %d times", len(starts))
	}
}

func TestVoiceprintRegularMemberNoMemoryProfileKeepsStrangerIsolation(t *testing.T) {
	h := newTestHub(t)
	ctx := h_ctx(t)
	h.identity.SetVoiceprintEmbedder(identity.NewSpectralEmbedder(), 0.80, 0.08)

	// Upsert a regular household speaker with memory_profile: false and no HA user.
	must(t, h.identity.UpsertMember(ctx, identity.MemberRecord{
		MemberID:        "regular_1",
		DisplayName:     "Regular One",
		Role:            domain.RoleSenior,
		NoMemoryProfile: true,
		Active:          true,
	}))
	regularPCM := synthHarmonicPCM16(16000, 1200, []float64{210, 420, 630})
	strangerPCM := synthHarmonicPCM16(16000, 1200, []float64{130, 195, 260, 1400, 2800})
	must(t, h.identity.EnrollSample(ctx, "regular_1", regularPCM))

	node, ok := h.nodes.Profile(study)
	if !ok {
		t.Fatal("missing test node")
	}
	node.PrivacyLevel = domain.PrivacyPrivate

	// 1. Regular household speaker resolves as Identified with full role ToolRole,
	//    but zero personal memory read/write authority and no private memory access.
	regSpk := h.identity.Resolve(ctx, identity.IdentityInput{Node: node, AudioPCM16: regularPCM})
	if regSpk.Kind != domain.IdentityIdentified || regSpk.MemberID != "regular_1" || regSpk.Policy.ToolRole != domain.RoleSenior {
		t.Fatalf("expected identified senior regular_1, got %+v", regSpk)
	}
	if regSpk.Policy.AllowPrivateMemory {
		t.Fatalf("expected AllowPrivateMemory=false for memory_profile=false member")
	}
	if regSpk.Policy.WriteAuthority.HasWriteScopes() {
		t.Fatalf("expected no durable write scopes for memory_profile=false member, got %+v", regSpk.Policy.WriteAuthority)
	}
	for _, sc := range regSpk.Policy.AllowedReadScopes {
		if sc.Scope == domain.ScopeMember {
			t.Fatalf("expected no ScopeMember read scope for memory_profile=false member, got %+v", regSpk.Policy.AllowedReadScopes)
		}
	}

	// 2. Unenrolled stranger still resolves distinctly as Unenrolled.
	strSpk := h.identity.Resolve(ctx, identity.IdentityInput{Node: node, AudioPCM16: strangerPCM})
	if strSpk.Kind != domain.IdentityUnenrolled || strSpk.MemberID != "" || strSpk.Policy.ToolRole != domain.RoleUnenrolled {
		t.Fatalf("expected stranger to remain unenrolled, got %+v", strSpk)
	}
}

func h_ctx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}
