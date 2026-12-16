"""Replay 16 kHz PCM through the ESPHome microWakeWord frontend and LiteRT model."""

from __future__ import annotations

import wave

HEADS = ("general", "child", "confusable")
STRIDE = 3
FEATURE_STEP_MS = 10


def check_tensors(interpreter, *, heads=None):
    import numpy as np

    inputs, outputs = interpreter.get_input_details(), interpreter.get_output_details()
    if len(inputs) != 1 or len(outputs) != 1:
        raise ValueError("expected one input and one output with internal streaming state")
    input_spec, output_spec = inputs[0], outputs[0]
    if input_spec["shape"].tolist() != [1, STRIDE, 40] or input_spec["dtype"] != np.int8:
        raise ValueError("expected INT8 [1,3,40] microWakeWord streaming input")
    scale, zero = input_spec["quantization"]
    if zero != -128 or not 0.100 < scale < 0.104:
        raise ValueError(f"incompatible microWakeWord input quantization: {scale}, {zero}")
    allowed = (1, len(HEADS)) if heads is None else (heads,)
    if not any(output_spec["shape"].tolist() == [1, width] for width in allowed) or output_spec["dtype"] != np.uint8:
        raise ValueError(f"expected UINT8 [1,N] output with N in {allowed}")
    if output_spec["quantization"] != (1 / 256, 0):
        raise ValueError("expected uint8 logistic probability quantization (1/256, 0)")
    return input_spec, output_spec


class PcmStream:
    """One stream: retain frontend and model state across contiguous PCM chunks."""

    def __init__(self, model, *, heads=None):
        import numpy as np
        from ai_edge_litert.interpreter import Interpreter
        from pymicro_features import MicroFrontend

        self._interpreter = Interpreter(model_path=str(model), num_threads=1)
        self._interpreter.allocate_tensors()
        input_spec, output_spec = check_tensors(self._interpreter, heads=heads)
        self._input_index, self._output_index = input_spec["index"], output_spec["index"]
        self.width = int(output_spec["shape"][1])
        self._frontend = MicroFrontend()
        self._features = np.empty((1, STRIDE, 40), dtype=np.int8)
        self._offset = 0
        self._pending = b""

    def process(self, pcm: bytes):
        """Return one uint8 row per fresh inference, with no invented tail samples."""
        import numpy as np

        if len(pcm) % 2:
            raise ValueError("PCM must contain complete signed little-endian 16-bit samples")
        pcm = self._pending + pcm
        position = 0
        scores = []
        while position + 320 <= len(pcm):
            output = self._frontend.process_samples(pcm[position:position + 320])
            if not 0 < output.samples_read <= 160:
                raise ValueError("microWakeWord frontend returned an invalid sample count")
            position += output.samples_read * 2
            if not output.features:
                continue
            raw = np.rint(np.asarray(output.features) * 25.6).astype(np.int32)
            self._features[0, self._offset] = np.clip((raw * 256 + 333) // 666 - 128, -128, 127)
            self._offset += 1
            if self._offset == STRIDE:
                self._interpreter.set_tensor(self._input_index, self._features)
                self._interpreter.invoke()
                scores.append(self._interpreter.get_tensor(self._output_index)[0])
                self._offset = 0
        self._pending = pcm[position:]
        return np.asarray(scores, dtype=np.uint8).reshape(-1, self.width)

    def wav(self, path):
        """Read a 16 kHz, mono, 16-bit PCM WAV without resetting the stream."""
        import numpy as np

        try:
            with wave.open(str(path), "rb") as clip:
                if (clip.getframerate(), clip.getnchannels(), clip.getsampwidth()) != (16000, 1, 2):
                    raise ValueError(f"{path}: expected 16 kHz mono 16-bit PCM WAV")
                return np.concatenate([self.process(pcm) for pcm in iter(lambda: clip.readframes(16000), b"")]) if clip.getnframes() else np.empty((0, self.width), dtype=np.uint8)
        except (wave.Error, EOFError) as error:
            raise ValueError(f"{path}: invalid PCM WAV: {error}") from error
