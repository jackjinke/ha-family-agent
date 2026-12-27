import hashlib
import json
from pathlib import Path

import pytest
import yaml

from wakeword_toolkit.cli import main
from wakeword_toolkit.recipe import load_recipe

EXAMPLE = Path(__file__).resolve().parents[1] / "recipe.example.yaml"
PERSONAS = ("adult_male", "adult_female", "senior", "child")
CONFUSABLES = ("hey ancient", "hi agent", "hey urgent")
MODEL_BYTES = b"example model bytes used only to check provenance"
MODEL_HASH = hashlib.sha256(MODEL_BYTES).hexdigest()


def sha256(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def write_json(path, data):
    path.write_text(json.dumps(data), encoding="utf-8")
    return path


def read_json(path):
    return json.loads(path.read_text(encoding="utf-8"))


def run(*args):
    return main([str(arg) for arg in args])


@pytest.fixture
def recipe_path(tmp_path):
    recipe = yaml.safe_load(EXAMPLE.read_text(encoding="utf-8"))
    recipe["calibration"] = dict(q_min=174, q_max=176, w_min=1, w_max=2)
    recipe["hil"].update(min_soak_seconds=4, max_gap_ms=1100, max_poisson_fa_per_hour=10000)
    path = tmp_path / "recipe.yaml"
    path.write_text(yaml.safe_dump(recipe), encoding="utf-8")
    return path


def traces(path, split, *, failed=False, personas=PERSONAS, missed_persona=None):
    rows = []

    def clip(kind, scores, **labels):
        clip_id = f"{split}-{len(rows)}"
        rows.append({
            "id": clip_id,
            "source_group": clip_id,
            "audio_sha256": hashlib.sha256(clip_id.encode()).hexdigest(),
            "kind": kind,
            "scores": [0] * 40 + scores,
            **labels,
        })

    for persona in personas:
        miss = persona == missed_persona or (failed and persona == "child")
        clip("positive", [0, 0] if miss else [235, 235], persona=persona)
    for phrase, scores in zip(CONFUSABLES, ([255, 0], [175, 175], [110, 113]), strict=True):
        clip("confusable", [255, 255] if failed else scores, phrase=phrase)
    clip("ambient", [255, 255] if failed else [0, 0])
    return write_json(path, {"split": split, "model_sha256": MODEL_HASH, "clips": rows})


def calibrate_run(tmp_path, recipe_path, *, failed_test=False):
    validation = traces(tmp_path / "validation.json", "validation")
    testing = traces(tmp_path / "testing.json", "testing", failed=failed_test)
    calibration = tmp_path / "calibration.json"
    assert run("calibrate", recipe_path, validation, "--testing-sha256", sha256(testing), "--output", calibration) == 0
    return validation, testing, calibration


def test_recipe_validates():
    recipe = load_recipe(EXAMPLE)
    assert (recipe.phrase, recipe.language, recipe.hardware.profile) == ("Hey Agent", "en", "es7210_37.5db")
    assert set(recipe.personas) == set(PERSONAS)
    assert run("validate-recipe", EXAMPLE) == 0


@pytest.mark.parametrize(("path", "value", "diagnostic"), [
    (("phrase",), None, "phrase"),
    (("negative_ratio",), 0.2, "sum to 1"),
    (("personas", "senior"), None, "senior"),
    (("confusables",), [" HEY  AGENT "], "target phrase"),
    (("hardware", "sample_rate_hz"), True, "sample_rate_hz"),
    (("hardware", "mic_gain_db"), 24, "mic_gain_db"),
    (("calibration", "q_min"), 254, "q_min"),
    (("acceptance", "min_persona_recall"), float("nan"), "min_persona_recall"),
    (("hil", "max_gap_ms"), 499, "max_gap_ms"),
])
def test_recipe_rejects_invalid_field(recipe_path, path, value, diagnostic):
    data = yaml.safe_load(recipe_path.read_text(encoding="utf-8"))
    fields = data if len(path) == 1 else data[path[0]]
    if value is None:
        fields.pop(path[-1])
    else:
        fields[path[-1]] = value
    recipe_path.write_text(yaml.safe_dump(data), encoding="utf-8")
    with pytest.raises(ValueError, match=diagnostic):
        load_recipe(recipe_path)


def test_duplicate_yaml_keys_fail_closed(recipe_path):
    with recipe_path.open("a", encoding="utf-8") as stream:
        stream.write("\nphrase: override\n")
    with pytest.raises(ValueError, match="duplicate key.*phrase"):
        load_recipe(recipe_path)


def test_calibration_uses_validation_only(tmp_path, recipe_path, capsys):
    _, testing, threshold_file = calibrate_run(tmp_path, recipe_path)
    threshold = read_json(threshold_file)
    assert (threshold["q"], threshold["w"]) == (175, 2)
    wrong_output = tmp_path / "wrong-calibration.json"
    assert run("calibrate", recipe_path, testing, "--testing-sha256", sha256(testing), "--output", wrong_output) == 2
    assert "validation split" in capsys.readouterr().err
    assert not wrong_output.exists()


@pytest.mark.parametrize("failed", [False, True])
def test_test_report_enforces_each_gate(tmp_path, recipe_path, failed):
    validation, testing, calibration = calibrate_run(tmp_path, recipe_path, failed_test=failed)
    output = tmp_path / "test-report.json"
    assert run("evaluate", recipe_path, validation, calibration, testing, "--output", output) == int(failed)
    report = read_json(output)
    assert report["passed"] is not failed
    gates = report["gates"]
    assert gates["persona_recall"]["adult_female"]["actual"] == 1.0
    assert gates["persona_recall"]["child"]["actual"] == (0.0 if failed else 1.0)
    assert gates["persona_recall"]["child"]["passed"] is not failed
    assert gates["ambient_fa_per_hour"]["actual"] == pytest.approx(3600 / 1.26 if failed else 0.0)
    assert gates["ambient_fa_per_hour"]["passed"] is not failed
    assert gates["confusable_fa_rate"]["actual"] == (1.0 if failed else 0.0)
    assert gates["confusable_fa_rate"]["passed"] is not failed
    assert run("evaluate", recipe_path, validation, calibration, testing, "--output", output) == 2


def test_custom_persona_cannot_mask_a_recall_failure(tmp_path, recipe_path):
    recipe = yaml.safe_load(recipe_path.read_text(encoding="utf-8"))
    personas = (*PERSONAS, "passed")
    recipe["personas"] = dict.fromkeys(personas, 0.2)
    recipe_path.write_text(yaml.safe_dump(recipe), encoding="utf-8")
    validation = traces(tmp_path / "validation.json", "validation", personas=personas)
    testing = traces(tmp_path / "testing.json", "testing", personas=personas, missed_persona="child")
    calibration, output = tmp_path / "calibration.json", tmp_path / "test-report.json"
    assert run("calibrate", recipe_path, validation, "--testing-sha256", sha256(testing), "--output", calibration) == 0
    assert run("evaluate", recipe_path, validation, calibration, testing, "--output", output) == 1
    gates = read_json(output)["gates"]
    assert gates["persona_recall"]["passed"]["passed"] is True
    assert gates["persona_recall"]["child"]["passed"] is False
    assert gates["ambient_fa_per_hour"]["passed"] and gates["confusable_fa_rate"]["passed"]


@pytest.mark.parametrize(("tamper", "error"), [
    ("testing", "seal"),
    ("non_testing", "testing split"),
    ("overlap", "shared source_group"),
    ("threshold", "calibration does not match"),
])
def test_evaluation_refuses_broken_seals(tmp_path, recipe_path, capsys, tamper, error):
    validation = traces(tmp_path / "validation.json", "validation")
    testing = traces(tmp_path / "testing.json", "testing")
    if tamper in {"overlap", "non_testing"}:
        data = read_json(testing)
        if tamper == "overlap":
            data["clips"][0]["source_group"] = "validation-0"
        else:
            data["split"] = "training"
        write_json(testing, data)
    calibration = tmp_path / "calibration.json"
    assert run("calibrate", recipe_path, validation, "--testing-sha256", sha256(testing), "--output", calibration) == 0
    if tamper == "testing":
        testing.write_text(testing.read_text(encoding="utf-8") + "\n", encoding="utf-8")
    if tamper == "threshold":
        write_json(calibration, {**read_json(calibration), "q": 176})
    output = tmp_path / "test-report.json"
    assert run("evaluate", recipe_path, validation, calibration, testing, "--output", output) == 2
    assert error in capsys.readouterr().err
    assert not output.exists()


def capture(path, *, missing=(), wakes=0, mode="soak", bad_cutoff=False):
    segments = [("ambient", {})] if mode == "soak" else [
        *(("positive", {"persona": persona}) for persona in PERSONAS),
        *(("confusable", {"phrase": phrase}) for phrase in CONFUSABLES),
    ]
    windows, serial = [], []
    for idx, (kind, labels) in enumerate(segments):
        start = idx * 5000
        windows.append({
            "id": f"segment-{idx}", "kind": kind, "start_ms": start, "end_ms": start + 5000,
            "audio_sha256": hashlib.sha256(str(idx).encode()).hexdigest(), "playback_ok": True,
            **labels,
        })
        serial.extend(
            {"t_ms": start + 250 + slot * 500, "line":
                "\x1b[0;32m[I][hil:284]: HIL_MIC rms_db=-35.0 peak_db=-25.0 peak=1843 "
                f"clipped=0 n=8000 gain=37.5 cutoff={176 if bad_cutoff and slot == 0 else 175}\x1b[0m"}
            for slot in range(10) if slot not in missing
        )
        count = wakes if mode == "soak" else int(kind == "positive")
        serial.extend(
            {"t_ms": start + 300 + index * 100, "line":
                "[I][hil:196]: HIL_WAKE phrase=Hey Agent gain=37.5 cutoff=175"}
            for index in range(count)
        )
    return write_json(path, {
        "mode": mode, "model_sha256": MODEL_HASH, "hardware_profile": "es7210_37.5db", "w": 2,
        "driver": {"node_id": "living_room_satellite", "serial_port": "/dev/serial/by-id/example_voice_node",
                   "serial_baud": 115200, "playback_host": "192.0.2.10", "playback_device_id": "example_playback_device"},
        "capture_end_ms": len(windows) * 5000, "windows": windows,
        "serial": sorted(serial, key=lambda record: record["t_ms"]),
    })


@pytest.mark.parametrize(("missing", "coverage", "gap", "bad_cutoff"), [
    ((1, 4, 7), False, True, False),
    ((3, 4), True, False, False),
    ((8, 9), True, False, False),
    ((2, 6), True, True, False),
    ((), True, True, True),
])
def test_hil_fails_closed_on_incomplete_or_invalid_telemetry(tmp_path, recipe_path, missing, coverage, gap, bad_cutoff):
    _, _, calibration = calibrate_run(tmp_path, recipe_path)
    recording = capture(tmp_path / "capture.json", missing=missing, bad_cutoff=bad_cutoff)
    output = tmp_path / "hil-report.json"
    passed = coverage and gap and not bad_cutoff
    assert run("hil-score", recipe_path, calibration, recording, "--output", output) == int(not passed)
    report = read_json(output)
    gates = report["windows"][0]["gates"]
    assert gates["microphone_coverage"]["passed"] is coverage
    assert gates["microphone_gap_ms"]["passed"] is gap
    assert gates["telemetry_valid"]["passed"] is not bad_cutoff
    assert report["passed"] is passed
    assert report["capture_sha256"] == sha256(recording)
    if not passed:
        assert report["metrics"]["ambient"]["poisson_upper95_fa_per_hour"] is None


def test_hil_rejects_a_different_firmware_window(tmp_path, recipe_path, capsys):
    _, _, calibration = calibrate_run(tmp_path, recipe_path)
    recording = capture(tmp_path / "capture.json")
    write_json(recording, {**read_json(recording), "w": 1})
    output = tmp_path / "hil-report.json"
    assert run("hil-score", recipe_path, calibration, recording, "--output", output) == 2
    assert "sliding window" in capsys.readouterr().err
    assert not output.exists()


@pytest.mark.parametrize(("wakes", "expected_upper"), [(0, 2.995732273553991), (3, 7.753656527932725)])
def test_hil_poisson_uses_exact_one_sided_upper_bound(tmp_path, recipe_path, wakes, expected_upper):
    _, _, calibration = calibrate_run(tmp_path, recipe_path)
    recording = capture(tmp_path / "capture.json", wakes=wakes)
    output = tmp_path / "hil-report.json"
    assert run("hil-score", recipe_path, calibration, recording, "--output", output) == 0
    ambient = read_json(output)["metrics"]["ambient"]
    assert ambient["false_accepts"] == wakes
    assert ambient["poisson_upper95_fa_per_hour"] == pytest.approx(expected_upper * 3600 / 5, rel=1e-12)


def test_hil_benchmark_checks_personas_and_confusables(tmp_path, recipe_path):
    _, _, calibration = calibrate_run(tmp_path, recipe_path)
    recording = capture(tmp_path / "capture.json", mode="benchmark")
    output = tmp_path / "benchmark-report.json"
    assert run("hil-score", recipe_path, calibration, recording, "--output", output) == 0
    gates = read_json(output)["gates"]
    assert set(gates["persona_recall"]) == set(PERSONAS)
    assert all(gate["actual"] == 1 for gate in gates["persona_recall"].values())
    assert gates["confusable_fa_rate"]["actual"] == 0


def test_manifest_export_validates_and_preserves_provenance(tmp_path, recipe_path):
    validation, testing, calibration = calibrate_run(tmp_path, recipe_path)
    evaluation = tmp_path / "test-report.json"
    assert run("evaluate", recipe_path, validation, calibration, testing, "--output", evaluation) == 0
    model = tmp_path / "candidate.bin"
    model.write_bytes(MODEL_BYTES)
    destination = tmp_path / "export"
    assert run("export-manifest", recipe_path, calibration, evaluation, model, "--output", destination) == 0
    manifest_path = destination / "manifest.json"
    manifest = read_json(manifest_path)
    assert manifest == {
        "type": "micro", "version": 2, "wake_word": "Hey Agent", "model": "model.tflite",
        "author": "Local model trainer", "trained_languages": ["en"],
        "micro": {"probability_cutoff": 175 / 255,
        "sliding_window_size": 2, "tensor_arena_size": 30000,
        "feature_step_size": 10, "minimum_esphome_version": "2024.7.0"},
    }
    ledger = read_json(destination / "provenance.json")["sha256"]
    assert ledger == {key: sha256(path) for key, path in {
        "recipe": recipe_path, "validation": validation, "testing": testing, "calibration": calibration,
        "evaluation": evaluation, "model": destination / manifest["model"], "manifest": manifest_path,
    }.items()}
    assert (destination / manifest["model"]).read_bytes() == MODEL_BYTES
    report = read_json(evaluation)
    report["gates"]["persona_recall"]["child"]["actual"] = 0.0
    altered = write_json(tmp_path / "altered-report.json", report)
    rejected_gate = tmp_path / "rejected-gate"
    assert run("export-manifest", recipe_path, calibration, altered, model, "--output", rejected_gate) == 2
    assert not rejected_gate.exists()
    model.write_bytes(b"different model")
    rejected = tmp_path / "rejected"
    assert run("export-manifest", recipe_path, calibration, evaluation, model, "--output", rejected) == 2
    assert not rejected.exists()


def v8_clip(clip_id, kind, scores, **label):
    return {
        "id": clip_id, "source_group": clip_id, "kind": kind,
        "audio_sha256": hashlib.sha256(clip_id.encode()).hexdigest(),
        "scores": scores, **label,
    }


def v8_traces(path, split, clips):
    return write_json(path, {
        "split": split, "model_sha256": MODEL_HASH,
        "heads": ["general", "child", "confusable"], "clips": clips,
    })


def test_v8_scores_four_fresh_outputs_with_strict_veto_and_candidate_escalation(tmp_path):
    low = [0, 0, 0]
    # Equal wake means only collect. An above-threshold confusable mean vetoes
    # until it falls to exactly the cutoff; the earlier candidate still escalates.
    no_wake = v8_clip("equal", "confusable", [[220, 220, 0]] * 4, phrase="hi agent")
    startup = v8_clip("startup", "ambient", [[255, 255, 0]] * 3)
    overlap_then_child = v8_clip(
        "positive", "positive",
        [[221, 224, 181]] * 4 + [[221, 224, 177]] + [[221, 224, 0]] * 6
        + [low] * 4 + [[0, 221, 0]] * 9,
        persona="child",
    )
    source = v8_traces(tmp_path / "scores.json", "validation", [no_wake, startup, overlap_then_child])
    result = tmp_path / "metrics.json"
    assert run("score-v8", source, "--output", result) == 0
    metrics = read_json(result)["metrics"]
    assert metrics["confusable"]["false_accepts"] == 0
    assert metrics["confusable"]["phrases"]["hi agent"]["candidate"] == 1
    assert metrics["ambient"]["false_accepts_per_hour"] == 0
    assert metrics["ambient"]["candidate"] == 0
    observed = metrics["personas"]["child"]
    assert (observed["general"], observed["child"], observed["candidate"], observed["hits"]) == (1, 1, 2, 1)


def test_v8_freezes_validation_thresholds_and_rejects_unsealed_testing(tmp_path, capsys):
    validation = v8_traces(tmp_path / "validation.json", "validation", [
        v8_clip("val-target", "positive", [[225, 0, 0]] * 4, persona="adult_female"),
        v8_clip("val-negative", "confusable", [[215, 0, 0]] * 4, phrase="hi agent"),
        v8_clip("val-background", "ambient", [[0, 0, 0]] * 4),
    ])
    testing = v8_traces(tmp_path / "testing.json", "testing", [
        v8_clip("test-target", "positive", [[219, 0, 0]] * 4, persona="adult_female"),
    ])
    settings = {
        "grid": {"general": [210, 220], "child": [210, 220], "confusable": [180], "candidate": [115]},
        "limits": {"ambient_fa_per_hour": 1, "confusable_fa_rate": 0},
    }
    settings_path = write_json(tmp_path / "settings.json", settings)
    calibration = tmp_path / "calibration.json"
    commands = ("calibrate-v8", validation, settings_path, "--testing-sha256", sha256(testing), "--output", calibration)
    assert run(*commands) == 2
    assert "requires child validation positives" in capsys.readouterr().err
    settings["grid"]["child"] = [220]
    write_json(settings_path, settings)
    assert run(*commands) == 0
    assert read_json(calibration)["cutoffs"]["general"] == 220
    score = tmp_path / "test-report.json"
    assert run("evaluate-v8", validation, calibration, testing, "--output", score) == 0
    assert read_json(score)["metrics"]["personas"]["adult_female"]["recall"] == 0
    with testing.open("a", encoding="utf-8") as f:
        f.write("\n")
    assert run("evaluate-v8", validation, calibration, testing, "--output", tmp_path / "bad-report.json") == 2
    assert "seal" in capsys.readouterr().err


def test_labeler_server_discovery_spans_tags_parent_padding_and_containment(tmp_path):
    import threading
    import urllib.error
    import urllib.request
    import wave

    from wakeword_toolkit.labeler import make_labeler_server, parse_speakers_arg

    def make_wav(path, seconds):
        path.parent.mkdir(parents=True, exist_ok=True)
        with wave.open(str(path), "wb") as wf:
            wf.setnchannels(1)
            wf.setsampwidth(2)
            wf.setframerate(16000)
            wf.writeframes(b"\x00\x00" * int(16000 * seconds))

    pack = tmp_path / "pack"
    audio_root = tmp_path / "parents"
    make_wav(pack / "clips" / "c1.wav", 2.0)
    make_wav(audio_root / "parent.wav", 6.0)
    outside = tmp_path / "secret.wav"
    make_wav(outside, 1.0)

    write_json(pack / "meta.json", {
        "groups": {
            "g1": [
                {"id": "P01", "file": "clips/c1.wav", "asr": "sample wake", "source_file": "parent.wav", "start_s": 2.0, "end_s": 4.0},
                {"id": "BAD", "file": "../secret.wav", "asr": "escape"},
            ]
        },
        "group_labels": {"g1": "Group 1"},
    })
    labels_out = tmp_path / "out" / "labels.json"
    srv = make_labeler_server(
        pack,
        host="127.0.0.1",
        port=0,
        labels_path=labels_out,
        audio_root=audio_root,
        speakers=parse_speakers_arg("sp1:Speaker One,sp2:Speaker Two"),
    )
    port = srv.server_address[1]
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()
    try:
        base = f"http://127.0.0.1:{port}"
        with urllib.request.urlopen(f"{base}/api/state", timeout=5) as r:
            st = json.loads(r.read().decode("utf-8"))
        assert len(st["items"]) == 2
        assert st["items"][0]["has_parent"] is True
        assert [s["id"] for s in st["speakers"]] == ["sp1", "sp2"]
        assert any(t["id"] == "connected_cmd" for t in st["tags"])

        # Parent context expansion returns 4.0s (2.0s + 1.0s left + 1.0s right) WAV slice
        with urllib.request.urlopen(f"{base}/api/audio/P01?pad_left=1.0&pad_right=1.0", timeout=5) as r:
            wav_bytes = r.read()
            assert r.headers["X-Slice-Start"] == "1.0"
            assert r.headers["X-Slice-End"] == "5.0"
        assert len(wav_bytes) == 44 + 16000 * 2 * 4

        # Path traversal outside pack root is strictly rejected
        try:
            urllib.request.urlopen(f"{base}/api/audio/BAD", timeout=5)
            raise AssertionError("expected 404 for escaped path")
        except urllib.error.HTTPError as exc:
            assert exc.code == 404

        # Atomic save persists verdict + multiple spans + condition tags
        payload = {
            "P01": {
                "verdict": "pos",
                "speaker": "sp1",
                "tags": ["connected_cmd", "multi_wake"],
                "spans": [
                    {"start_s": 0.2, "end_s": 1.1, "speaker": "sp1"},
                    {"start_s": 1.4, "end_s": 2.3, "speaker": "sp2"},
                ],
            }
        }
        req = urllib.request.Request(
            f"{base}/api/save",
            data=json.dumps(payload).encode("utf-8"),
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=5) as r:
            res = json.loads(r.read().decode("utf-8"))
        assert res == {"ok": True, "count": 1}
        assert read_json(labels_out) == payload
    finally:
        srv.shutdown()
        srv.server_close()
        thread.join(timeout=2)
