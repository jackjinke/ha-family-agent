"""Shared frontend for personal scalar wake and multi-head inference."""

from pathlib import Path

from esphome import automation
import esphome.codegen as cg
from esphome.components import micro_wake_word, microphone
import esphome.config_validation as cv
from esphome.const import CONF_ID, CONF_MICROPHONE, CONF_MODE, CONF_MODEL
from esphome.core import CORE, HexInt
import esphome.final_validate as fv

from .personal import load_bank

DEPENDENCIES = ["micro_wake_word", "microphone", "psram"]

CONF_SCALAR_DETECTOR = "scalar_detector"
CONF_PERSONAL = "personal_wake_path"
CONF_RAW_DATA_ID = "raw_data_id"
CONF_TENSOR_ARENA_SIZE = "tensor_arena_size"
CONF_ON_DECISION = "on_decision"
CONF_ON_FAILURE = "on_failure"
CUTOFFS = {"general_cutoff": 220, "child_cutoff": 220, "confusable_cutoff": 180, "candidate_cutoff": 115}

ns = cg.esphome_ns.namespace("wake_heads")
WakeHeads = ns.class_("WakeHeads", cg.Component)


def _validate_mode(config):
    mode = config[CONF_MODE]
    if config[CONF_PERSONAL] and (mode != "scalar" or CONF_SCALAR_DETECTOR not in config):
        raise cv.Invalid("Personal wake requires a scalar detector and scalar mode", [CONF_PERSONAL])
    if mode == "scalar":
        if config[CONF_MODEL]:
            raise cv.Invalid("Select shadow or active when setting a V8 model", [CONF_MODE])
        return config
    path = config[CONF_MODEL]
    if not path:
        raise cv.Invalid("A local V8 .tflite model is required", [CONF_MODEL])
    with path.open("rb") as model:
        header = model.read(8)
    if len(header) != 8 or header[4:] != b"TFL3":
        raise cv.Invalid("Expected a TFLite FlatBuffer", [CONF_MODEL])
    if mode == "shadow" and CONF_SCALAR_DETECTOR not in config:
        raise cv.Invalid("Shadow mode needs a scalar wake authority", [CONF_SCALAR_DETECTOR])
    if config["candidate_cutoff"] >= min(config["general_cutoff"], config["child_cutoff"]):
        raise cv.Invalid("Candidate cutoff must be lower than both wake cutoffs", ["candidate_cutoff"])
    return config


def _validate_capture(config):
    full = fv.full_config.get()
    if (config[CONF_MODE] == "active" or config[CONF_PERSONAL]) and not full.get("proximity_wake", {}).get("url"):
        raise cv.Invalid("Active or personal wake requires direct_ws for pronunciation-specific VAD", [CONF_MODE])
    if descriptor := config[CONF_PERSONAL]:
        models = full["micro_wake_word"]["models"]
        if len(models) != 1 or models[0][CONF_MODEL]["type"] != "local":
            raise cv.Invalid("Personal wake requires exactly one local scalar model", [CONF_PERSONAL])
        try:
            # Keep validated bytes out of config dumps, and embed exactly the bank we checked.
            CORE.data["wake_heads"] = load_bank(descriptor, Path(models[0][CONF_MODEL]["path"]))
        except (OSError, ValueError, KeyError, TypeError) as error:
            raise cv.Invalid(f"Invalid personal wake files: {error}", [CONF_PERSONAL]) from error
    return config


CONFIG_SCHEMA = cv.All(
    cv.Schema({
        cv.GenerateID(): cv.declare_id(WakeHeads),
        cv.Required(CONF_MICROPHONE): cv.use_id(microphone.Microphone),
        cv.Optional(CONF_MODE, default="scalar"): cv.one_of("scalar", "shadow", "active"),
        cv.GenerateID(CONF_RAW_DATA_ID): cv.declare_id(cg.uint8),
        cv.Optional(CONF_MODEL, default=""): cv.Any(cv.one_of(""), cv.file_),
        cv.Optional(CONF_PERSONAL, default=""): cv.Any(cv.one_of(""), cv.file_),
        cv.Optional(CONF_SCALAR_DETECTOR): cv.use_id(micro_wake_word.MicroWakeWord),
        cv.Optional(CONF_TENSOR_ARENA_SIZE, default=98304): cv.int_range(min=16384, max=524288),
        **{cv.Optional(key, default=value): cv.uint8_t for key, value in CUTOFFS.items()},
        cv.Optional(CONF_ON_DECISION): automation.validate_automation(single=True),
        cv.Optional(CONF_ON_FAILURE): automation.validate_automation(single=True),
    }).extend(cv.COMPONENT_SCHEMA),
    cv.only_with_framework("esp-idf"),
    _validate_mode,
)

FINAL_VALIDATE_SCHEMA = _validate_capture


async def to_code(config):
    var = cg.new_Pvariable(config[CONF_ID])
    await cg.register_component(var, config)
    personal = bool(config[CONF_PERSONAL])
    if config[CONF_MODE] == "scalar" and not personal:
        return
    cg.add_define("USE_WAKE_HEADS")
    cg.add(var.set_microphone(await cg.get_variable(config[CONF_MICROPHONE])))
    if personal or config[CONF_MODE] == "shadow":
        cg.add(var.set_scalar_detector(await cg.get_variable(config[CONF_SCALAR_DETECTOR])))
    if personal:
        cg.add_define("USE_PERSONAL_WAKE")
        bank = CORE.data["wake_heads"]
        data = cg.progmem_array(config[CONF_RAW_DATA_ID], [HexInt(byte) for byte in bank])
        cg.add(var.set_personal_bank(data, len(bank)))
    else:
        model = config[CONF_MODEL].read_bytes()
        data = cg.progmem_array(config[CONF_RAW_DATA_ID], [HexInt(byte) for byte in model])
        cg.add(var.set_model(data, len(model), config[CONF_TENSOR_ARENA_SIZE]))
    cg.add(var.set_cutoffs(*(config[key] for key in CUTOFFS)))
    if CONF_ON_DECISION in config:
        await automation.build_automation(
            var.get_decision_trigger(),
            [(cg.uint8, "cutoff"), (cg.bool_, "gentle_vad"), (cg.bool_, "candidate")],
            config[CONF_ON_DECISION],
        )
    if CONF_ON_FAILURE in config:
        await automation.build_automation(var.get_failure_trigger(), [], config[CONF_ON_FAILURE])
