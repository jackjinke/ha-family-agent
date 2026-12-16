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

func h_ctx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}
