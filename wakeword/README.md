# Wake-word toolkit / 唤醒词工具包

This standalone `uv` project selects ESPHome microWakeWord thresholds, scores an untouched test split, and checks physical playback evidence. Run it from `wakeword/`. Keep recordings, trained models, recipes with real device identifiers, and run artifacts in a **private** workspace; none are needed to run the tests.

## Recipe and offline evaluation / 配方与离线评估

1. Copy `recipe.example.yaml` to your private workspace and adjust it for the target language, speaker personas, confusable phrases, and hardware. `positive_ratio` and `negative_ratio` describe the desired training mix; persona weights describe the positive mix and break calibration ties. The hardware settings must match both the streaming inference runner and ESPHome.
2. Train and run streaming inference outside this project. Group clips by original recording source or speaker before splitting so augmentations and repeats cannot leak across training, `validation`, and `testing`. Export the validation and testing model traces described below, using the same model for both.
3. Have the custodian of the test split record its SHA-256 **before** calibration and withhold the test traces. Calibrate on validation only. Once q and w are frozen, release the exact sealed test file. If testing fails and you make changes, prepare a **new** held-out split before trying again. A SHA-256 seal detects byte changes, not who viewed or created a file.

```sh
cd wakeword
uv run wakeword-toolkit validate-recipe "$WORK/recipe.yaml"
uv run wakeword-toolkit calibrate "$WORK/recipe.yaml" "$WORK/validation.json" \
  --testing-sha256 "$TESTING_SHA256" --output "$WORK/calibration.json"
uv run wakeword-toolkit evaluate "$WORK/recipe.yaml" "$WORK/validation.json" \
  "$WORK/calibration.json" "$WORK/testing.json" --output "$WORK/evaluation.json"
uv run wakeword-toolkit export-manifest "$WORK/recipe.yaml" "$WORK/calibration.json" \
  "$WORK/evaluation.json" "$WORK/candidate.tflite" --output "$WORK/deployment"
```

`q` is the uint8 cutoff and `w` is the number of inference outputs in the moving average. Calibration first rejects candidates exceeding either validation false-accept limit, then maximizes worst-persona recall and weighted recall. Evaluation verifies the validation decision and tests the exact frozen pair: **every** persona must meet the recall floor, ambient detections must meet the false-alarms/hour limit, and the fraction of confusable clips that trigger must meet the confusable limit. Missing coverage fails a gate. CLI status: `0` success/pass, `1` completed scoring with a failed gate, `2` invalid input or an artifact could not be written. Existing output files are never overwritten.

### Inference trace JSON

Each split has `split` (`validation` or `testing`), `model_sha256` (the model file digest), and `clips`. Each clip has `id`, `source_group`, `audio_sha256` (the input audio digest), `kind`, and `scores` (one byte value per *fresh* inference output, no repeated feature ticks). Use `persona` for `positive`, `phrase` for `confusable`, and neither for `ambient`. Supply every configured persona and confusable and at least one ambient trace in each split. Use a continuous clip for each uninterrupted ambient stream; the detector starts fresh per clip. Include actual startup audio in the traces rather than inserting score padding. Duration is inferred from the emitted outputs, `feature_step_size_ms`, and `inference_stride`. Reuse neither audio bytes nor source groups between validation and testing.

The export directory contains `manifest.json`, `model.tflite`, and `provenance.json`. ESPHome resolves the model next to the manifest. Compare the hashes in the ledger against the exact input and deployed files with `sha256sum`; the ledger is not a signature. Confirm the tensor arena size on the target Node. An offline pass allows export to a test bench; it is not a substitute for a physical pass before deployment.

## Physical benchmark and soak / 实机测试与长时验证

Play known positive and confusable clips through a real speaker for a `benchmark`. Run a separate `soak` using continuous audio with no target phrase. Use a bench driver appropriate to your equipment; it must timestamp complete serial lines and actual playback windows on the **same host monotonic clock**, record whether each playback succeeded, and preserve the raw capture. The toolkit scores this evidence; it does not control a player, provision ESPHome, or attest a driver-produced file. For driver scripts, `uv sync --extra hil` adds `pyserial` and `requests`; core scoring does not need them.

```sh
uv run wakeword-toolkit hil-score "$WORK/recipe.yaml" "$WORK/calibration.json" \
  "$WORK/bench-capture.json" --output "$WORK/bench-report.json"
uv run wakeword-toolkit hil-score "$WORK/recipe.yaml" "$WORK/calibration.json" \
  "$WORK/soak-capture.json" --output "$WORK/soak-report.json"
```

Capture JSON fields:

- `mode`: `benchmark` or `soak`; `model_sha256`, `hardware_profile`, and `w` (effective firmware sliding window); `driver` with the recipe's `serial_port`, `serial_baud`, `node_id`, `playback_host`, and `playback_device_id`; `capture_end_ms`, relative to run start.
- `windows`: time-ordered, non-overlapping objects with `id`, `kind`, `start_ms`, `end_ms` (exclusive), `audio_sha256`, and boolean `playback_ok`. Include `persona` or `phrase` as for offline clips. Soak windows are all `ambient` and must cover the complete run without breaks.
- `serial`: time-ordered objects with `t_ms` (host-monotonic milliseconds since run start) and `line` (complete ESPHome line without its newline). The bench firmware must log microphone sample counts, levels, gain, and cutoff on the configured cadence and report target wakes while rearming the detector locally. Ordinary ESPHome log prefixes and ANSI colors are accepted:

```text
[I][hil:284]: HIL_MIC rms_db=-35.0 peak_db=-25.0 peak=1843 clipped=0 n=8000 gain=37.5 cutoff=175
[I][hil:196]: HIL_WAKE phrase=hey family gain=37.5 cutoff=175
```

Each window needs successful playback, at least **80%** valid microphone cadence slots (duplicate packets do not increase coverage), valid gain/cutoff and wake telemetry, and no oversized gap, including at the start and end. The benchmark enforces persona and confusable gates. The soak must also meet the minimum *covered* duration and the one-sided exact Poisson 95% false-alarms/hour upper bound. With zero alarms the bound is `−ln(0.05) / covered hours`, not zero. An invalid ambient window invalidates the run's rate estimate; keep the capture and report to diagnose the failure. The interval assumes an approximately stationary Poisson count process; correlated wakes can weaken that interpretation.

Run the offline suite with `uv run --with pytest --with pyyaml pytest -v`. No hardware or private recordings are used by the suite.
