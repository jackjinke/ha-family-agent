#pragma once

#include "esphome/core/defines.h"

#ifdef USE_PROXIMITY_WAKE_WS

#include <array>
#include <atomic>
#include <memory>
#include <string>

#include "esp_heap_caps.h"
#include "esp_websocket_client.h"
#include "freertos/FreeRTOS.h"
#include "freertos/queue.h"
#include "freertos/task.h"

namespace esphome::proximity_wake {

struct FreePSRAM {
  void operator()(uint8_t *p) const { heap_caps_free(p); }
};
using AudioBytes = std::unique_ptr<uint8_t, FreePSRAM>;

#ifdef USE_PROXIMITY_WAKE_PROBE
struct WakeSnippet;
#endif

// One ESPHome main-loop producer of control messages, one I2S producer of
// audio blocks, and a sender task. Socket callbacks never run automations.
class ProximitySocket {
 public:
  bool start(const char *url, const char *ca, const std::string &token,
             const char *client_cert, const char *client_key);
  uint32_t connection() const { return this->connection_.load(); }  // Odd when connected.
  bool send(std::string message, uint32_t flush_capture = 0);
#ifdef USE_PROXIMITY_WAKE_PROBE
  void send_probe(std::string header, WakeSnippet snippet, uint32_t capture);
#endif
  bool receive(AudioBytes &data, size_t &size, uint32_t connection);
  void restart();

  void set_capture(uint32_t capture) { this->capture_.store(capture); }
  bool push_audio(uint32_t capture, const uint8_t *data, size_t size);

 private:
  static constexpr size_t AUDIO_BLOCK_SIZE = 640;
  // Buffer up to 1.6 s in PSRAM so the 1.0 s claim prebuffer and any optional wake probe fit without dropping frames.
  static constexpr size_t AUDIO_BLOCK_COUNT = 80;
  struct AudioBlock {
    uint32_t capture;
    uint16_t size;
    std::array<uint8_t, AUDIO_BLOCK_SIZE> pcm;
  };
  struct TxMessage {
    uint32_t connection;
    uint32_t flush_capture;
    std::string text;
#ifdef USE_PROXIMITY_WAKE_PROBE
    uint32_t probe_capture{0};
    AudioBytes probe_pcm{};
    size_t probe_size{0};
    size_t probe_start{0};
#endif
  };
  struct RxMessage {
    uint32_t connection;
    uint8_t *data;
    size_t size;
  };

  static void event_(void *ctx, esp_event_base_t base, int32_t event, void *data);
  static void tx_entry_(void *ctx);
  void on_event_(int32_t event, const esp_websocket_event_data_t &data);
  void receive_fragment_(const esp_websocket_event_data_t &data);
  void tx_loop_();
  void disconnect_();
  bool send_audio_(uint32_t connection);
#ifdef USE_PROXIMITY_WAKE_PROBE
  bool send_probe_(TxMessage &message);
  std::atomic<uint32_t> pending_probe_{0};
#endif

  esp_websocket_client_handle_t client_{nullptr};
  QueueHandle_t tx_queue_{nullptr};
  QueueHandle_t rx_queue_{nullptr};
  TaskHandle_t tx_task_{nullptr};
  std::atomic<uint32_t> connection_{0};
  std::atomic<bool> restart_requested_{false};

  AudioBytes fragment_;
  size_t fragment_size_{0};
  size_t frame_offset_{0};

  std::atomic<uint32_t> capture_{0};
  AudioBlock *audio_{nullptr};
  std::atomic<uint32_t> audio_head_{0};
  std::atomic<uint32_t> audio_tail_{0};
};

}  // namespace esphome::proximity_wake

#endif
