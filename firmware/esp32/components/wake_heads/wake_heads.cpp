#include "wake_heads.h"

#ifdef USE_WAKE_HEADS
#include <algorithm>

#include "esphome/core/application.h"
#include "esphome/core/log.h"
#include "wake_interpreter.h"

namespace esphome::wake_heads {
namespace {

constexpr char TAG[] = "wake_heads";
constexpr size_t SAMPLE_RATE = 16000;
constexpr size_t BLOCK_SAMPLES = SAMPLE_RATE * WakeInterpreter::STEP_MS / 1000;
constexpr size_t INFERENCE_QUEUE_BYTES = SAMPLE_RATE * sizeof(int16_t) / 4;

class WakeFrontend {
 public:
  ~WakeFrontend() { FrontendFreeStateContents(&this->state_); }

  bool initialize() {
    using namespace micro_wake_word;
    static_assert(PREPROCESSOR_FEATURE_SIZE == WakeInterpreter::FEATURES);
    FrontendConfig config{};
    config.window = {FEATURE_DURATION_MS, WakeInterpreter::STEP_MS};
    config.filterbank.num_channels = PREPROCESSOR_FEATURE_SIZE;
    config.filterbank.lower_band_limit = FILTERBANK_LOWER_BAND_LIMIT;
    config.filterbank.upper_band_limit = FILTERBANK_UPPER_BAND_LIMIT;
    config.noise_reduction = {NOISE_REDUCTION_SMOOTHING_BITS, NOISE_REDUCTION_EVEN_SMOOTHING,
                              NOISE_REDUCTION_ODD_SMOOTHING, NOISE_REDUCTION_MIN_SIGNAL_REMAINING};
    config.pcan_gain_control = {PCAN_GAIN_CONTROL_ENABLE_PCAN, PCAN_GAIN_CONTROL_STRENGTH, PCAN_GAIN_CONTROL_OFFSET,
                               PCAN_GAIN_CONTROL_GAIN_BITS};
    config.log_scale = {LOG_SCALE_ENABLE_LOG, LOG_SCALE_SCALE_SHIFT};
    return FrontendPopulateState(&config, &this->state_, SAMPLE_RATE) != 0;
  }

  FrontendOutput push(const int16_t *audio, size_t samples, size_t *used) {
    return FrontendProcessSamples(&this->state_, audio, samples, used);
  }

  static int8_t quantize(uint16_t feature) {
    // Exact integer mapping used by microWakeWord for the vendor frontend's 0..666 bins.
    return static_cast<int8_t>(std::min((int(feature) * 256 + 333) / 666, 255) - 128);
  }

 private:
  FrontendState state_{};
};

const char *route_name(Route route) {
  switch (route) {
    case Route::GENERAL: return "general";
    case Route::CHILD: return "child";
    case Route::CANDIDATE: return "candidate";
    case Route::VETOED: return "vetoed";
    default: return "none";
  }
}

}  // namespace

void WakeHeads::setup() {
  if (this->is_failed()) return;
  if (this->scalar_detector_ != nullptr) {
    auto models = this->scalar_detector_->get_wake_words();
    if (this->scalar_detector_->get_features_step_size() != WakeInterpreter::STEP_MS || models.size() != 1) {
      ESP_LOGE(TAG, "Shared inference requires one visible 10 ms scalar model; falling back to stock detection");
      this->mark_failed();
      return;
    }
    this->scalar_ = models.front();
  }
  this->audio_ = ring_buffer::RingBuffer::create(INFERENCE_QUEUE_BYTES);
  this->events_ = xQueueCreate(8, sizeof(Event));
  if (!this->audio_ || this->events_ == nullptr ||
      xTaskCreate(&WakeHeads::task_entry_, "wake_heads", 8192, this, 3, &this->task_) != pdPASS) {
    ESP_LOGE(TAG, "Cannot start shared wake worker");
    if (this->events_ != nullptr) {
      vQueueDelete(this->events_);
      this->events_ = nullptr;
    }
    this->audio_.reset();
    this->mark_failed();
  }
}

void WakeHeads::dump_config() {
#ifdef USE_PERSONAL_WAKE
  ESP_LOGCONFIG(TAG, "Wake: scalar with local pronunciation matching");
#else
  ESP_LOGCONFIG(TAG, "V8 wake: %s; thresholds general=%u child=%u confusable=%u candidate=%u",
                this->scalar_detector_ ? "shadow (scalar wake authority)" : "active", this->cutoffs_.general,
                this->cutoffs_.child, this->cutoffs_.confusable, this->cutoffs_.candidate);
#endif
}

void WakeHeads::start() {
  if (!this->is_failed() && !this->is_running()) {
    this->epoch_.fetch_add(1);
    this->microphone_->start();
    xTaskNotifyGive(this->task_);
  }
}

void WakeHeads::stop() {
  if (this->is_running()) {
    this->epoch_.fetch_add(1);
    this->microphone_->stop();
  }
}

void WakeHeads::feed_audio(const uint8_t *data, size_t size) {
  const auto epoch = this->epoch_.load();
  if ((epoch & 1u) == 0 || epoch != this->accepting_epoch_.load(std::memory_order_relaxed)) {
    return;
  }
  std::unique_lock<std::mutex> lock(this->writer_, std::try_to_lock);
  if (!lock.owns_lock()) {
    this->overflow_.store(true);
    return;
  }
  if (epoch != this->accepting_epoch_.load(std::memory_order_relaxed)) return;
  size &= ~size_t(1);
  if (this->audio_->write_without_replacement(data, size, 0, false) != size) {
    this->overflow_.store(true);
  }
}

void WakeHeads::loop() {
  if (this->failed_.load()) {
    this->stop();
    this->mark_failed();
    this->failure_.trigger();
    return;
  }
  Event event;
  while (xQueueReceive(this->events_, &event, 0) == pdPASS) {
    if (event.epoch == this->epoch_.load()) {
      this->decision_.trigger(event.cutoff, event.gentle, event.candidate);
    }
  }
}

void WakeHeads::emit_(Event event) {
  if (xQueueSend(this->events_, &event, 0) != pdPASS) {
    ESP_LOGW(TAG, "Wake decision queue overflow");
  }
  App.wake_loop_threadsafe();
}

void WakeHeads::fail_(const char *reason) {
  ESP_LOGE(TAG, "%s", reason);
  this->failed_.store(true);
  App.wake_loop_threadsafe();
}

void WakeHeads::task_entry_(void *self) { static_cast<WakeHeads *>(self)->task_loop_(); }

void WakeHeads::task_loop_() {
  while (true) {
    ulTaskNotifyTake(pdTRUE, portMAX_DELAY);
    while (this->is_running() && !this->failed_.load()) {
      this->detect_(this->epoch_.load());
    }
  }
}

void WakeHeads::detect_(uint32_t epoch) {
  if ((epoch & 1u) == 0) {
    return;
  }
  auto reset_queue = [&]() {
    std::lock_guard<std::mutex> lock(this->writer_);
    this->audio_->reset();
    this->overflow_.store(false);
    this->accepting_epoch_.store(epoch, std::memory_order_relaxed);
  };
  WakeFrontend frontend;
  if (!frontend.initialize()) {
    this->fail_("Cannot initialize the microWakeWord frontend");
    return;
  }
  std::unique_ptr<WakeInterpreter> v8;
  if (this->model_ != nullptr && !this->shadow_disabled_) {
    v8 = std::make_unique<WakeInterpreter>();
    if (!v8->initialize(this->model_, this->model_size_, this->arena_size_)) {
      if (this->scalar_ == nullptr) {
        this->fail_("Cannot initialize active V8 inference");
        return;
      }
      ESP_LOGW(TAG, "Disabling V8 shadow; scalar wake authority is unaffected");
      this->shadow_disabled_ = true;
      v8.reset();
    }
  }
#ifdef USE_PERSONAL_WAKE
  static_assert(PersonalWake::FEATURES == WakeInterpreter::FEATURES);
  bool scalar_enabled = true;
  bool candidate_latched = false;
  this->scalar_->reset_probabilities();
#endif
  reset_queue();
  WakeDecision decisions(this->cutoffs_);
  int16_t pcm[BLOCK_SAMPLES];
  int8_t features[WakeInterpreter::FEATURES];
  while (this->epoch_.load() == epoch) {
    const size_t samples = this->audio_->read(pcm, sizeof(pcm), pdMS_TO_TICKS(25)) / sizeof(int16_t);
    if (this->overflow_.load()) {
      ESP_LOGW(TAG, "Audio inference lagged; dropping an incomplete feature stream");
      if (this->scalar_ == nullptr || !this->model_) {
        break;  // Reset the frontend, model and partial template window together.
      }
      reset_queue();
      this->shadow_disabled_ = true;
      v8.reset();  // Don't let shadow load disrupt scalar wake authority.
      continue;
    }
    for (size_t offset = 0; offset < samples && this->epoch_.load() == epoch;) {
      size_t consumed = 0;
      const auto output = frontend.push(pcm + offset, samples - offset, &consumed);
      offset += consumed;
      if (output.size == 0) {
        continue;
      }
      for (size_t bin = 0; bin < WakeInterpreter::FEATURES; ++bin) {
        features[bin] = WakeFrontend::quantize(output.values[bin]);
      }
      // Keep ESPHome's native scalar inference, user enable switch and wake threshold.
      if (this->scalar_ != nullptr) {
        if (!this->scalar_->perform_streaming_inference(features)) {
          this->fail_("Scalar inference failed");
          break;
        }
#ifdef USE_PERSONAL_WAKE
        if (!this->scalar_->is_enabled()) {
          if (scalar_enabled) {
            this->personal_.reset();
            this->scalar_->reset_probabilities();
            scalar_enabled = candidate_latched = false;
          }
          continue;
        }
        scalar_enabled = true;
        const uint8_t match = this->personal_.push(features);
        const bool fresh = this->scalar_->get_unprocessed_probability_status();
        const auto scalar = fresh ? this->scalar_->determine_detected() : micro_wake_word::DetectionEvent{};
        if (fresh && scalar.average_probability <= this->cutoffs_.candidate) candidate_latched = false;
        if (scalar.detected || match) {
          // A template hit may be rejected by the room gate. It must never
          // clear a real scalar wake still building up in the same phrase.
          this->emit_({epoch, scalar.detected ? this->scalar_->get_probability_cutoff() : match, match != 0, false});
          if (scalar.detected) this->scalar_->reset_probabilities();
        } else if (fresh && !candidate_latched && scalar.average_probability > this->cutoffs_.candidate) {
          candidate_latched = true;
          this->emit_({epoch, this->cutoffs_.candidate, false, true});
        }
#else
        if (this->scalar_->get_unprocessed_probability_status() && this->scalar_->determine_detected().detected) {
          this->emit_({epoch, this->scalar_->get_probability_cutoff(), false, false});
          this->scalar_->reset_probabilities();
        }
#endif
      }
      if (!v8) {
        continue;
      }
      Scores scores;
      const auto result = v8->push(features, scores);
      if (result == WakeInterpreter::Result::ERROR) {
        if (this->scalar_ == nullptr) {
          this->fail_("Active V8 inference failed");
          break;
        }
        ESP_LOGW(TAG, "V8 shadow inference failed; continuing scalar wake");
        this->shadow_disabled_ = true;
        v8.reset();
      } else if (result == WakeInterpreter::Result::OUTPUT) {
        const auto decision = decisions.push(scores);
        if (decision.route != Route::NONE) {
          ESP_LOGD(TAG, "%s V8: %s general=%u child=%u confusable=%u gentle=%s",
                   this->scalar_ ? "Shadow" : "Active", route_name(decision.route), decision.mean[0], decision.mean[1],
                   decision.mean[2], YESNO(decision.gentle));
          const bool candidate = this->scalar_ != nullptr || !decision.is_wake();
          this->emit_({epoch, decision.cutoff, decision.gentle && !candidate, candidate});
        }
      }
    }
    if (this->failed_.load()) {
      break;
    }
  }
  this->accepting_epoch_.store(0, std::memory_order_relaxed);
#ifdef USE_PERSONAL_WAKE
  this->personal_.reset();
#endif
  if (this->scalar_ != nullptr) {
    this->scalar_->unload_model();
  }
}

}  // namespace esphome::wake_heads
#endif
