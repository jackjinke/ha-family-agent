#pragma once

#include "esphome/core/defines.h"

#ifdef USE_WAKE_HEADS
#include <memory>

#include <tensorflow/lite/micro/micro_interpreter.h>
#include <tensorflow/lite/micro/micro_mutable_op_resolver.h>

#include "esphome/core/helpers.h"
#include "wake_decision.h"

namespace esphome::wake_heads {

class WakeInterpreter {
 public:
  static constexpr size_t FEATURES = 40;
  static constexpr size_t STEP_MS = 10;
  static constexpr size_t STRIDE = 3;
  enum class Result { PENDING, OUTPUT, ERROR };

  bool initialize(const uint8_t *bytes, size_t size, size_t arena_size);
  Result push(const int8_t features[FEATURES], Scores &scores);

 private:
  static constexpr size_t VARIABLES_BYTES = 2048;
  struct FreeArena {
    void operator()(uint8_t *buffer) const { RAMAllocator<uint8_t>().deallocate(buffer, 0); }
  };

  std::unique_ptr<uint8_t, FreeArena> arena_;
  std::unique_ptr<uint8_t, FreeArena> variables_;
  tflite::MicroMutableOpResolver<20> ops_;
  std::unique_ptr<tflite::MicroInterpreter> interpreter_;
  TfLiteTensor *input_{nullptr};
  const TfLiteTensor *output_{nullptr};
  size_t stride_step_{0};
};

}  // namespace esphome::wake_heads
#endif
