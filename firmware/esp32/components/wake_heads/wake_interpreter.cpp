#include "wake_interpreter.h"

#ifdef USE_WAKE_HEADS
#include <cmath>
#include <cstring>

#include <tensorflow/compiler/mlir/lite/schema/schema_utils.h>
#include <tensorflow/lite/schema/schema_generated.h>

#include "esphome/core/log.h"

namespace esphome::wake_heads {
namespace {

constexpr char TAG[] = "wake_heads";
using Resolver = tflite::MicroMutableOpResolver<20>;

// TFLite Micro does not support arbitrary FlatBuffers. Register only builtins
// used by this model, limited to the supported streaming microWakeWord ops.
bool register_ops(const tflite::Model &model, Resolver &resolver) {
  const auto *codes = model.operator_codes();
  if (codes == nullptr) {
    return false;
  }
  for (const auto *code : *codes) {
    const auto builtin = tflite::GetBuiltinCode(code);
    if (resolver.FindOp(builtin) != nullptr) {
      continue;
    }
    TfLiteStatus status = kTfLiteError;
    switch (builtin) {
#define WAKE_OP(opcode, registration) \
  case tflite::BuiltinOperator_##opcode: \
    status = resolver.Add##registration(); \
    break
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
    if (status != kTfLiteOk) {
      ESP_LOGE(TAG, "Unsupported V8 operator: %s", tflite::EnumNameBuiltinOperator(builtin));
      return false;
    }
  }
  return true;
}

}  // namespace

bool WakeInterpreter::initialize(const uint8_t *bytes, size_t size, size_t arena_size) {
  flatbuffers::Verifier verifier(bytes, size);
  if (!tflite::VerifyModelBuffer(verifier)) {
    ESP_LOGE(TAG, "Invalid V8 TFLite FlatBuffer");
    return false;
  }
  const auto *model = tflite::GetModel(bytes);
  if (model->version() != TFLITE_SCHEMA_VERSION || !register_ops(*model, this->ops_)) {
    return false;
  }
  RAMAllocator<uint8_t> allocator;
  this->arena_.reset(allocator.allocate(arena_size));
  this->variables_.reset(allocator.allocate(VARIABLES_BYTES));
  if (!this->arena_ || !this->variables_) {
    ESP_LOGE(TAG, "Cannot allocate V8 tensor arenas");
    return false;
  }
  auto *variable_arena = tflite::MicroAllocator::Create(this->variables_.get(), VARIABLES_BYTES);
  auto *variables = tflite::MicroResourceVariables::Create(variable_arena, 20);
  if (variables == nullptr) {
    ESP_LOGE(TAG, "Cannot allocate V8 state variables");
    return false;
  }
  this->interpreter_ = std::make_unique<tflite::MicroInterpreter>(model, this->ops_, this->arena_.get(), arena_size,
                                                                 variables);
  if (this->interpreter_->AllocateTensors() != kTfLiteOk || this->interpreter_->inputs_size() != 1 ||
      this->interpreter_->outputs_size() != 1) {
    ESP_LOGE(TAG, "Cannot allocate V8 tensors (%zu-byte arena)", arena_size);
    return false;
  }
  this->input_ = this->interpreter_->input(0);
  this->output_ = this->interpreter_->output(0);
  if (this->input_->type != kTfLiteInt8 || this->input_->dims->size != 3 || this->input_->dims->data[0] != 1 ||
      this->input_->dims->data[1] != STRIDE || this->input_->dims->data[2] != FEATURES ||
      this->input_->params.zero_point != -128 || !(std::abs(this->input_->params.scale - 26.0f / 255) <= 0.00001f) ||
      this->output_->type != kTfLiteUInt8 ||
      this->output_->dims->size != 2 || this->output_->dims->data[0] != 1 || this->output_->dims->data[1] != 3 ||
      this->output_->params.scale != 1.0f / 256 || this->output_->params.zero_point != 0) {
    ESP_LOGE(TAG, "Expected V8 input INT8 [1,3,40] and probability output UINT8 [1,3]");
    return false;
  }
  ESP_LOGD(TAG, "V8 interpreter uses %zu of %zu arena bytes", this->interpreter_->arena_used_bytes(), arena_size);
  return true;
}

WakeInterpreter::Result WakeInterpreter::push(const int8_t features[FEATURES], Scores &scores) {
  memcpy(this->input_->data.int8 + this->stride_step_ * FEATURES, features, FEATURES);
  if (++this->stride_step_ != STRIDE) {
    return Result::PENDING;
  }
  this->stride_step_ = 0;
  if (this->interpreter_->Invoke() != kTfLiteOk) {
    return Result::ERROR;
  }
  memcpy(scores.data(), this->output_->data.uint8, scores.size());
  return Result::OUTPUT;
}

}  // namespace esphome::wake_heads
#endif
