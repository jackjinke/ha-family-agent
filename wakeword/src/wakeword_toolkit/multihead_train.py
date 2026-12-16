"""Train and quantize a three-head streaming MixedNet using local microWakeWord features."""

from __future__ import annotations

import argparse
import json
import math
from pathlib import Path

from .artifacts import sha256_file, write_artifact
from .streaming import HEADS, STRIDE, check_tensors

# A missing label is not a negative. Ordinary wake examples do not label the
# pronunciation head, and unannotated background need not be phrase confusables.
_LABELS = {
    "wake": (1, -1, 0),
    "child_wake": (1, 1, 0),
    "confusable": (0, 0, 1),
    "nonwake": (0, 0, -1),
    "ambient": (0, 0, 0),
}


def _sources(manifest, base, np):
    from mmap_ninja.ragged import RaggedMmap

    if not isinstance(manifest, list):
        raise ValueError("training sources must be an array")
    sources = []
    opened = {}
    for row in manifest:
        if not isinstance(row, dict) or not {"path", "class", "share"} <= row.keys() <= {"path", "class", "share", "ranges"}:
            raise ValueError("each source needs path, class and share, with optional ranges")
        category, share = row["class"], row["share"]
        if (not isinstance(category, str) or category not in _LABELS
                or type(share) not in (int, float) or not np.isfinite(share) or share <= 0
                or not isinstance(row["path"], str) or not row["path"]):
            raise ValueError("invalid training source path, class or share")
        path = base / row["path"]
        if path not in opened:
            opened[path] = RaggedMmap(str(path))
        data = opened[path]
        ranges = row.get("ranges", [[0, len(data)]])
        if not isinstance(ranges, list) or not ranges:
            raise ValueError("ranges must be a nonempty array of [start, end) pairs")
        indices = []
        last = 0
        for bounds in ranges:
            if (not isinstance(bounds, list) or len(bounds) != 2 or any(type(i) is not int for i in bounds)
                    or not last <= bounds[0] < bounds[1] <= len(data)):
                raise ValueError("ranges must be ordered, disjoint, and within the mmap")
            indices.extend(range(*bounds))
            last = bounds[1]
        sources.append((data, indices, category, float(share)))
    required = {"wake", "child_wake", "confusable", "ambient"}
    if not required <= {category for _, _, category, _ in sources}:
        raise ValueError("training sources must cover wake, child_wake, confusable, and ambient")
    return sources


def _batches(sources, frames, batch_size, seed, np, *, augment):
    rng = np.random.default_rng(seed)
    shares = np.array([share for _, _, _, share in sources], dtype=np.float64)
    shares /= shares.sum()
    x = np.empty((batch_size, frames, 40), dtype=np.float32)
    y = np.empty((batch_size, len(HEADS)), dtype=np.float32)
    while True:
        selections = rng.choice(len(sources), batch_size, p=shares)
        x.fill(0)
        for i, source in enumerate(selections):
            data, indices, category, _ = sources[source]
            features = data[indices[rng.integers(len(indices))]]
            if features.ndim != 2 or features.shape[1] != 40 or not len(features):
                raise ValueError("expected nonempty [frames,40] microWakeWord features")
            # Known phrases are right-aligned. Unannotated negatives should also
            # supervise windows that straddle their clip boundaries.
            if category in ("wake", "child_wake", "confusable"):
                end = len(features) - (int(rng.integers(0, 3)) if len(features) >= 3 else 0)
            else:
                end = int(rng.integers(1, len(features) + frames))
            begin = end - frames
            start, stop = max(begin, 0), min(end, len(features))
            x[i, start - begin:stop - begin] = features[start:stop]
            y[i] = _LABELS[category]
            if augment:
                for _ in range(2):
                    t = int(rng.integers(frames - 4))
                    x[i, t:t + int(rng.integers(5))] = 0
                f = int(rng.integers(37))
                x[i, :, f:f + int(rng.integers(4))] = 0
        yield x, y


def _train(args, tf, np, mixednet, utils, modes):
    with args.architecture.open() as source:
        flags_args = json.load(source)
    if not isinstance(flags_args, list) or not all(isinstance(flag, str) for flag in flags_args):
        raise ValueError("MixedNet architecture must be an array of argument strings")
    parser = argparse.ArgumentParser(add_help=False)
    mixednet.model_parameters(parser)
    flags = parser.parse_args(flags_args)
    if flags.stride != STRIDE or args.frames % STRIDE or args.frames < 6:
        raise ValueError("expected stride 3 and a training window divisible by 3")
    if args.steps <= 0 or args.batch_size <= 0 or not 0 < args.learning_rate < math.inf:
        raise ValueError("steps, batch size and learning rate must be positive")
    if not 0 < args.distillation < math.inf:
        raise ValueError("distillation weight must be finite and positive")
    with args.sources.open() as source:
        sources = _sources(json.load(source), args.sources.parent, np)

    tf.keras.utils.set_random_seed(args.seed)
    shape = (args.frames, 40)
    teacher = mixednet.model(flags, shape, None)
    teacher.load_weights(args.donor)
    teacher.trainable = False
    base = mixednet.model(flags, shape, None)
    base.load_weights(args.donor)
    donor_kernel, donor_bias = base.layers[-1].get_weights()
    # Dense columns have independent sigmoid scores, not a softmax. Reuse the
    # donor's general head, while the other columns start with independent weights.
    output = tf.keras.layers.Dense(len(HEADS), activation="sigmoid", name="wake_scores")(base.layers[-1].input)
    model = tf.keras.Model(base.input, output)
    kernel, bias = model.layers[-1].get_weights()
    kernel[:, :1], bias[:1] = donor_kernel, donor_bias
    model.layers[-1].set_weights((kernel, bias))
    optimizer = tf.keras.optimizers.Adam(args.learning_rate)
    optimizer.build(model.trainable_variables)

    @tf.function(jit_compile=args.xla)
    def step(x, y):
        target = tf.maximum(y, 0)
        # Child wake examples are precisely the cases where the scalar teacher
        # may be wrong; do not distill its general score there.
        teach = tf.squeeze(teacher(x, training=False), axis=1)
        with tf.GradientTape() as tape:
            prediction = model(x, training=True)
            bce = tf.keras.backend.binary_crossentropy(target, prediction)
            weight = tf.where(y[:, :2] == 0, 4.0, 1.0)
            weight = tf.concat((weight, tf.ones_like(y[:, 2:])), axis=1)
            losses = tf.reduce_mean(tf.where(y >= 0, bce * weight, 0), axis=0)
            distilled = tf.keras.backend.binary_crossentropy(teach, prediction[:, 0])
            distillation = tf.reduce_mean(tf.where(y[:, 1] != 1, distilled, 0))
            loss = tf.reduce_sum(losses) + args.distillation * distillation
        optimizer.apply_gradients(zip(tape.gradient(loss, model.trainable_variables), model.trainable_variables))
        return losses, distillation

    args.work.mkdir(parents=True, exist_ok=False)
    write_artifact(args.work / "training.json", {
        "architecture": flags_args, "sources": str(args.sources.resolve()),
        "sources_sha256": sha256_file(args.sources), "donor": str(args.donor.resolve()),
        "donor_sha256": sha256_file(args.donor), "tensorflow": tf.__version__,
        "frames": args.frames, "steps": args.steps, "batch_size": args.batch_size,
        "seed": args.seed, "learning_rate": args.learning_rate, "distillation": args.distillation,
        "xla": args.xla, "heads": list(HEADS),
    })
    batches = _batches(sources, args.frames, args.batch_size, args.seed, np, augment=True)
    for iteration in range(1, args.steps + 1):
        losses, distillation = step(*next(batches))
        if iteration == 1 or iteration % 250 == 0 or iteration == args.steps:
            print(f"step {iteration}: heads={losses.numpy().tolist()} distill={float(distillation):.5f}", flush=True)
    model.save_weights(args.work / "last.weights.h5")
    _convert(args, model, sources, tf, np, utils, modes)


def _convert(args, model, sources, tf, np, utils, modes):
    config = {"stride": STRIDE, "training_input_shape": (args.frames, 40)}
    saved = args.work / "saved-model"
    stream = utils.to_streaming_inference(model, config, modes.Modes.STREAM_INTERNAL_STATE_INFERENCE)
    archive = tf.keras.export.ExportArchive()
    archive.track(stream)
    archive.add_endpoint("serve", stream.call, input_signature=[tf.TensorSpec(stream.input.shape, tf.float32)])
    archive.write_out(saved)

    def representative():
        windows, _ = next(_batches(sources, args.frames, 64, args.seed + 1, np, augment=False))
        # Cover the frontend's fixed input range even if no loud examples reach it.
        windows[0, 0, :2] = (0, 26)
        for window in windows:
            for chunk in window.reshape(-1, 1, STRIDE, 40):
                yield [chunk]

    converter = tf.lite.TFLiteConverter.from_saved_model(str(saved))
    converter.optimizations = [tf.lite.Optimize.DEFAULT]
    converter._experimental_variable_quantization = True
    converter.target_spec.supported_ops = [tf.lite.OpsSet.TFLITE_BUILTINS_INT8]
    converter.inference_input_type = tf.int8
    converter.inference_output_type = tf.uint8
    converter.representative_dataset = representative
    model_bytes = converter.convert()
    interpreter = tf.lite.Interpreter(model_content=model_bytes, num_threads=1)
    interpreter.allocate_tensors()
    input_spec, output_spec = check_tensors(interpreter, heads=len(HEADS))
    interpreter.set_tensor(input_spec["index"], np.full((1, STRIDE, 40), -128, dtype=np.int8))
    interpreter.invoke()
    interpreter.get_tensor(output_spec["index"])
    args.output.parent.mkdir(parents=True, exist_ok=True)
    with args.output.open("xb") as output:
        output.write(model_bytes)
    write_artifact(args.work / "conversion.json", {
        "model_sha256": sha256_file(args.output), "checkpoint_sha256": sha256_file(args.work / "last.weights.h5"),
        "input": {"shape": input_spec["shape"].tolist(), "quantization": list(input_spec["quantization"])},
        "output": {"shape": output_spec["shape"].tolist(), "quantization": list(output_spec["quantization"])},
    })
    print(f"Converted: {args.output}", flush=True)


def add_training_command(commands):
    train = commands.add_parser("train-v8", help="transfer, distill and quantize a three-head streaming MixedNet")
    train.add_argument("sources", type=Path, help="training-only RaggedMmap source JSON")
    train.add_argument("architecture", type=Path, help="MixedNet architecture argument list JSON")
    train.add_argument("donor", type=Path, help="scalar MixedNet donor weights")
    train.add_argument("--work", required=True, type=Path, help="new training work directory")
    train.add_argument("--output", required=True, type=Path, help="new TFLite output")
    train.add_argument("--frames", type=int, default=414)
    train.add_argument("--steps", type=int, default=5000)
    train.add_argument("--batch-size", type=int, default=64)
    train.add_argument("--learning-rate", type=float, default=0.0001)
    train.add_argument("--distillation", type=float, default=1.0)
    train.add_argument("--seed", type=int, default=42)
    train.add_argument("--xla", action="store_true")
    train.set_defaults(action=run_training)


def run_training(args):
    if args.output.exists():
        raise ValueError("output model already exists")
    from microwakeword import mixednet, utils
    from microwakeword.layers import modes
    import numpy as np
    import tensorflow as tf

    _train(args, tf, np, mixednet, utils, modes)
    return 0
