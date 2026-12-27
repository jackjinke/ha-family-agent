#include "wake_tflm.h"

#include <algorithm>
#include <cmath>
#include <cstdio>
#include <cstring>
#include <memory>
#include <vector>

#include "frontend.h"
#include "frontend_util.h"
#include "tensorflow/lite/micro/c/common.h"
#include "tensorflow/lite/micro/micro_allocator.h"
#include "tensorflow/lite/micro/micro_interpreter.h"
#include "tensorflow/lite/micro/micro_mutable_op_resolver.h"
#include "tensorflow/lite/micro/micro_resource_variable.h"
#include "tensorflow/lite/micro/schema/schema_generated.h"

namespace {

constexpr int kSampleRate = 16000;
constexpr int kFeatures = 40;
constexpr int kStride = 3;
constexpr int kFeatureStepMS = 10;
constexpr int kFeatureDurationMS = 30;
constexpr size_t kVariablesBytes = 24 * 1024;

using Resolver = tflite::MicroMutableOpResolver<20>;

bool register_ops(const tflite::Model &model, Resolver &resolver, char *err_buf, size_t err_cap) {
    const auto *codes = model.operator_codes();
    if (!codes) {
        snprintf(err_buf, err_cap, "model has no operator codes");
        return false;
    }
    for (const auto *code : *codes) {
        auto builtin = code->builtin_code();
        if (builtin == tflite::BuiltinOperator_ADD && code->deprecated_builtin_code() != 0) {
            builtin = static_cast<tflite::BuiltinOperator>(code->deprecated_builtin_code());
        }
        if (resolver.FindOp(builtin) != nullptr) {
            continue;
        }
        TfLiteStatus st = kTfLiteError;
        switch (builtin) {
#define WAKE_OP(opcode, reg) \
    case tflite::BuiltinOperator_##opcode: st = resolver.Add##reg(); break
            WAKE_OP(ADD, Add);
            WAKE_OP(ASSIGN_VARIABLE, AssignVariable);
            WAKE_OP(AVERAGE_POOL_2D, AveragePool2D);
            WAKE_OP(CALL_ONCE, CallOnce);
            WAKE_OP(CONCATENATION, Concatenation);
            WAKE_OP(CONV_2D, Conv2D);
            WAKE_OP(DEPTHWISE_CONV_2D, DepthwiseConv2D);
            WAKE_OP(FULLY_CONNECTED, FullyConnected);
            WAKE_OP(LOGISTIC, Logistic);
            WAKE_OP(MAX_POOL_2D, MaxPool2D);
            WAKE_OP(MEAN, Mean);
            WAKE_OP(MUL, Mul);
            WAKE_OP(PACK, Pack);
            WAKE_OP(PAD, Pad);
            WAKE_OP(QUANTIZE, Quantize);
            WAKE_OP(READ_VARIABLE, ReadVariable);
            WAKE_OP(RESHAPE, Reshape);
            WAKE_OP(SPLIT_V, SplitV);
            WAKE_OP(STRIDED_SLICE, StridedSlice);
            WAKE_OP(VAR_HANDLE, VarHandle);
#undef WAKE_OP
            default:
                break;
        }
        if (st != kTfLiteOk) {
            snprintf(err_buf, err_cap, "unsupported TFLite builtin op %d (%s)",
                     static_cast<int>(builtin), tflite::EnumNameBuiltinOperator(builtin));
            return false;
        }
    }
    return true;
}

inline int8_t quantize_feature(uint16_t raw) {
    int q = (int(raw) * 256 + 333) / 666;
    if (q > 255) q = 255;
    return static_cast<int8_t>(q - 128);
}

}  // namespace

struct wake_tflm_ctx {
    std::vector<uint8_t> model_storage;
    std::vector<uint8_t> arena;
    std::vector<uint8_t> var_arena;
    Resolver ops;
    std::unique_ptr<tflite::MicroInterpreter> interpreter;
    TfLiteTensor *input = nullptr;
    TfLiteTensor *output = nullptr;
    int heads = 1;
    int stride_step = 0;

    FrontendState frontend{};
    bool frontend_ready = false;
    std::vector<int16_t> pending_pcm;
};

static bool init_frontend(wake_tflm_ctx *ctx) {
    if (ctx->frontend_ready) {
        FrontendFreeStateContents(&ctx->frontend);
        ctx->frontend_ready = false;
    }
    memset(&ctx->frontend, 0, sizeof(ctx->frontend));
    FrontendConfig cfg{};
    cfg.window.size_ms = kFeatureDurationMS;
    cfg.window.step_size_ms = kFeatureStepMS;
    cfg.filterbank.num_channels = kFeatures;
    cfg.filterbank.lower_band_limit = 125.0f;
    cfg.filterbank.upper_band_limit = 7500.0f;
    cfg.noise_reduction.smoothing_bits = 10;
    cfg.noise_reduction.even_smoothing = 0.025f;
    cfg.noise_reduction.odd_smoothing = 0.06f;
    cfg.noise_reduction.min_signal_remaining = 0.05f;
    cfg.pcan_gain_control.enable_pcan = 1;
    cfg.pcan_gain_control.strength = 0.95f;
    cfg.pcan_gain_control.offset = 80.0f;
    cfg.pcan_gain_control.gain_bits = 21;
    cfg.log_scale.enable_log = 1;
    cfg.log_scale.scale_shift = 6;
    if (!FrontendPopulateState(&cfg, &ctx->frontend, kSampleRate)) {
        return false;
    }
    ctx->frontend_ready = true;
    return true;
}

extern "C" int wake_tflm_create(const uint8_t *model_bytes, size_t model_len, size_t arena_bytes,
                                wake_tflm_ctx_t **out_ctx, int *out_heads, char *err_buf, size_t err_cap) {
    if (!model_bytes || model_len == 0 || !out_ctx) {
        snprintf(err_buf, err_cap, "empty model buffer");
        return -1;
    }
    if (arena_bytes < 32768) {
        arena_bytes = 65536;
    }
    auto ctx = std::make_unique<wake_tflm_ctx>();
    ctx->model_storage.assign(model_bytes, model_bytes + model_len);

    flatbuffers::Verifier verifier(ctx->model_storage.data(), ctx->model_storage.size());
    if (!tflite::VerifyModelBuffer(verifier)) {
        snprintf(err_buf, err_cap, "invalid TFLite FlatBuffer");
        return -1;
    }
    const auto *model = tflite::GetModel(ctx->model_storage.data());
    if (!model || model->version() != TFLITE_SCHEMA_VERSION) {
        snprintf(err_buf, err_cap, "unsupported TFLite schema version");
        return -1;
    }
    if (!register_ops(*model, ctx->ops, err_buf, err_cap)) {
        return -1;
    }

    ctx->arena.resize(arena_bytes);
    ctx->var_arena.resize(kVariablesBytes);
    auto *var_alloc = tflite::MicroAllocator::Create(ctx->var_arena.data(), ctx->var_arena.size());
    auto *vars = tflite::MicroResourceVariables::Create(var_alloc, 24);
    if (!vars) {
        snprintf(err_buf, err_cap, "failed to allocate TFLite Micro resource variables");
        return -1;
    }
    ctx->interpreter = std::make_unique<tflite::MicroInterpreter>(
        model, ctx->ops, ctx->arena.data(), ctx->arena.size(), vars);
    if (ctx->interpreter->AllocateTensors() != kTfLiteOk ||
        ctx->interpreter->inputs_size() != 1 || ctx->interpreter->outputs_size() != 1) {
        snprintf(err_buf, err_cap, "AllocateTensors failed (arena=%zu)", arena_bytes);
        return -1;
    }
    ctx->input = ctx->interpreter->input(0);
    ctx->output = ctx->interpreter->output(0);
    if (ctx->input->type != kTfLiteInt8 || ctx->input->dims->size != 3 ||
        ctx->input->dims->data[0] != 1 || ctx->input->dims->data[1] != kStride ||
        ctx->input->dims->data[2] != kFeatures) {
        snprintf(err_buf, err_cap, "expected input INT8 [1,3,40]");
        return -1;
    }
    if (ctx->output->type != kTfLiteUInt8 || ctx->output->dims->size != 2 ||
        ctx->output->dims->data[0] != 1 ||
        (ctx->output->dims->data[1] != 1 && ctx->output->dims->data[1] != 3)) {
        snprintf(err_buf, err_cap, "expected output UINT8 [1,1] or [1,3]");
        return -1;
    }
    ctx->heads = ctx->output->dims->data[1];
    if (!init_frontend(ctx.get())) {
        snprintf(err_buf, err_cap, "FrontendPopulateState failed");
        return -1;
    }
    if (out_heads) {
        *out_heads = ctx->heads;
    }
    *out_ctx = ctx.release();
    return 0;
}

extern "C" void wake_tflm_reset(wake_tflm_ctx_t *ctx) {
    if (!ctx) return;
    ctx->stride_step = 0;
    ctx->pending_pcm.clear();
    if (ctx->frontend_ready) {
        FrontendReset(&ctx->frontend);
    }
    if (ctx->interpreter) {
        ctx->interpreter->Reset();
    }
}

extern "C" int wake_tflm_process(wake_tflm_ctx_t *ctx, const int16_t *pcm, size_t num_samples,
                                 wake_tflm_step_t *out_steps, size_t max_steps, size_t *out_count,
                                 char *err_buf, size_t err_cap) {
    if (!ctx || !out_count) {
        snprintf(err_buf, err_cap, "null argument");
        return -1;
    }
    *out_count = 0;
    if (pcm && num_samples > 0) {
        ctx->pending_pcm.insert(ctx->pending_pcm.end(), pcm, pcm + num_samples);
    }

    size_t pos = 0;
    const size_t total = ctx->pending_pcm.size();
    while (pos < total && *out_count < max_steps) {
        size_t consumed = 0;
        FrontendOutput fout = FrontendProcessSamples(
            &ctx->frontend, ctx->pending_pcm.data() + pos, total - pos, &consumed);
        if (consumed == 0) {
            break;
        }
        pos += consumed;
        if (fout.size == 0) {
            continue;
        }
        wake_tflm_step_t &step = out_steps[*out_count];
        memset(&step, 0, sizeof(step));
        step.heads = static_cast<uint8_t>(ctx->heads);
        for (int b = 0; b < kFeatures; ++b) {
            int8_t q = quantize_feature(fout.values[b]);
            step.features[b] = q;
            ctx->input->data.int8[ctx->stride_step * kFeatures + b] = q;
        }
        if (++ctx->stride_step == kStride) {
            ctx->stride_step = 0;
            if (ctx->interpreter->Invoke() != kTfLiteOk) {
                snprintf(err_buf, err_cap, "TFLite Micro Invoke() failed");
                return -1;
            }
            step.has_score = 1;
            for (int h = 0; h < ctx->heads && h < 3; ++h) {
                step.scores[h] = ctx->output->data.uint8[h];
            }
        }
        (*out_count)++;
    }

    if (pos > 0) {
        ctx->pending_pcm.erase(ctx->pending_pcm.begin(), ctx->pending_pcm.begin() + static_cast<ptrdiff_t>(pos));
    }
    return 0;
}

extern "C" void wake_tflm_destroy(wake_tflm_ctx_t *ctx) {
    if (!ctx) return;
    if (ctx->frontend_ready) {
        FrontendFreeStateContents(&ctx->frontend);
        ctx->frontend_ready = false;
    }
    delete ctx;
}
