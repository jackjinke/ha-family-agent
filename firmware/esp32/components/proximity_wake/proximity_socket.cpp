#include "proximity_socket.h"

#ifdef USE_PROXIMITY_WAKE_WS

#include <algorithm>
#include <cstring>
#include <new>
#include <utility>

#include "esphome/core/log.h"

#ifdef USE_PROXIMITY_WAKE_PROBE
#include "mbedtls/base64.h"
#include "wake_probe.h"
#endif

namespace esphome::proximity_wake {

static constexpr char TAG[] = "proximity_socket";
static constexpr size_t MAX_MESSAGE_BYTES = 768 * 1024;
static constexpr uint32_t NETWORK_TIMEOUT_MS = 4000;
static constexpr uint32_t SEND_TIMEOUT_MS = 2000;

bool ProximitySocket::start(const char *url, const char *ca, const std::string &token,
                            const char *client_cert, const char *client_key) {
  esp_websocket_client_config_t config{};
  const std::string headers = token.empty() ? std::string{} : "Authorization: Bearer " + token + "\r\n";
  config.uri = url;
  config.transport = WEBSOCKET_TRANSPORT_OVER_SSL;
  config.cert_pem = ca;
  config.client_cert = client_cert;
  config.client_key = client_key;
  config.headers = headers.empty() ? nullptr : headers.c_str();
  config.enable_close_reconnect = true;
  config.network_timeout_ms = NETWORK_TIMEOUT_MS;
  config.reconnect_timeout_ms = 2000;
  config.buffer_size = 16384;
  config.task_name = "proximity_ws";
  config.task_stack = 6144;

  this->client_ = esp_websocket_client_init(&config);
  this->tx_queue_ = xQueueCreate(12, sizeof(TxMessage *));
  this->rx_queue_ = xQueueCreate(32, sizeof(RxMessage));
  void *audio = heap_caps_malloc(sizeof(AudioBlock) * AUDIO_BLOCK_COUNT, MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT);
  if (audio != nullptr) {
    this->audio_ = new (audio) AudioBlock[AUDIO_BLOCK_COUNT];
  }
  if (this->client_ != nullptr && this->tx_queue_ != nullptr && this->rx_queue_ != nullptr && audio != nullptr &&
      esp_websocket_register_events(this->client_, WEBSOCKET_EVENT_ANY, &ProximitySocket::event_, this) == ESP_OK &&
      xTaskCreate(&ProximitySocket::tx_entry_, "proximity_tx", 4096, this, tskIDLE_PRIORITY + 1,
                  &this->tx_task_) == pdPASS) {
    return true;
  }
  if (this->client_ != nullptr) {
    esp_websocket_client_destroy(this->client_);
    this->client_ = nullptr;
  }
  if (this->tx_queue_ != nullptr) {
    vQueueDelete(this->tx_queue_);
    this->tx_queue_ = nullptr;
  }
  if (this->rx_queue_ != nullptr) {
    vQueueDelete(this->rx_queue_);
    this->rx_queue_ = nullptr;
  }
  heap_caps_free(audio);
  this->audio_ = nullptr;
  return false;
}

bool ProximitySocket::send(std::string message, uint32_t flush_capture) {
  const auto connection = this->connection();
  if ((connection & 1U) == 0) {
    return false;
  }
  auto *entry = new (std::nothrow) TxMessage{connection, flush_capture, std::move(message)};
  if (entry == nullptr || xQueueSend(this->tx_queue_, &entry, 0) != pdPASS) {
    delete entry;
    this->restart();
    return false;
  }
  xTaskNotifyGive(this->tx_task_);
  return true;
}

#ifdef USE_PROXIMITY_WAKE_PROBE
void ProximitySocket::send_probe(std::string header, WakeSnippet snippet, uint32_t capture) {
  const auto connection = this->connection();
  if ((connection & 1U) == 0) {
    return;
  }
  auto *entry = new (std::nothrow) TxMessage{connection, 0, std::move(header), capture,
                                            std::move(snippet.pcm), snippet.size, snippet.start};
  if (capture != 0) {
    this->pending_probe_.store(capture);
  }
  if (entry == nullptr || xQueueSend(this->tx_queue_, &entry, 0) != pdPASS) {
    delete entry;
    if (capture != 0) {
      this->pending_probe_.compare_exchange_strong(capture, 0);
    }
    ESP_LOGW(TAG, "Could not queue optional wake probe");
    return;
  }
  xTaskNotifyGive(this->tx_task_);
}

bool ProximitySocket::send_probe_(TxMessage &message) {
  if (this->capture_.load() != message.probe_capture) {
    return true;
  }
  constexpr char FIELD[] = ",\"pcm16_b64\":\"";
  auto &header = message.text;
  header.pop_back();  // Append the payload to the object without allocating a second JSON document.
  header += FIELD;
  const size_t payload_capacity = 4 * ((message.probe_size + 2) / 3);
  AudioBytes text(static_cast<uint8_t *>(
      heap_caps_malloc(header.size() + payload_capacity + 2, MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT)));
  if (!text) {
    ESP_LOGW(TAG, "Could not allocate optional wake probe message");
    return true;
  }
  memcpy(text.get(), header.data(), header.size());
  auto *pcm = message.probe_pcm.get();
  if (message.probe_start != 0) {
    std::rotate(pcm, pcm + message.probe_start, pcm + message.probe_size);
  }
  size_t encoded = 0;
  const int result = mbedtls_base64_encode(text.get() + header.size(), payload_capacity + 1, &encoded,
                                          pcm, message.probe_size);
  message.probe_pcm.reset();
  if (result != 0) {
    ESP_LOGW(TAG, "Could not encode optional wake probe");
    return true;
  }
  text.get()[header.size() + encoded] = '"';
  text.get()[header.size() + encoded + 1] = '}';
  const size_t text_size = header.size() + encoded + 2;
  if (message.connection != this->connection() || this->capture_.load() != message.probe_capture) {
    return true;
  }
  return esp_websocket_client_send_text(this->client_, reinterpret_cast<const char *>(text.get()), text_size,
                                         pdMS_TO_TICKS(SEND_TIMEOUT_MS)) == static_cast<int>(text_size);
}
#endif

bool ProximitySocket::receive(AudioBytes &data, size_t &size, uint32_t connection) {
  RxMessage message;
  while (xQueueReceive(this->rx_queue_, &message, 0) == pdPASS) {
    data.reset(message.data);
    if (message.connection == connection) {
      size = message.size;
      return true;
    }
  }
  data.reset();
  return false;
}

void ProximitySocket::disconnect_() {
  auto connection = this->connection();
  while ((connection & 1U) != 0 &&
         !this->connection_.compare_exchange_weak(connection, connection + 1)) {
  }
  this->capture_.store(0);
}

void ProximitySocket::restart() {
  this->disconnect_();
  this->restart_requested_.store(true);
  xTaskNotifyGive(this->tx_task_);
}

bool ProximitySocket::push_audio(uint32_t capture, const uint8_t *data, size_t size) {
  auto head = this->audio_head_.load(std::memory_order_relaxed);
  const auto tail = this->audio_tail_.load(std::memory_order_acquire);
  while (size != 0) {
    if (head - tail == AUDIO_BLOCK_COUNT) {
      return false;
    }
    auto &block = this->audio_[head % AUDIO_BLOCK_COUNT];
    const size_t count = std::min(size, block.pcm.size());
    block.capture = capture;
    block.size = count;
    memcpy(block.pcm.data(), data, count);
    data += count;
    size -= count;
    this->audio_head_.store(++head, std::memory_order_release);
  }
  xTaskNotifyGive(this->tx_task_);
  return true;
}

bool ProximitySocket::send_audio_(uint32_t connection) {
  auto tail = this->audio_tail_.load(std::memory_order_relaxed);
  const auto head = this->audio_head_.load(std::memory_order_acquire);
  for (; tail != head; this->audio_tail_.store(++tail, std::memory_order_release)) {
    const auto &block = this->audio_[tail % AUDIO_BLOCK_COUNT];
    const auto capture = this->capture_.load();
#ifdef USE_PROXIMITY_WAKE_PROBE
    // The sender may already be past its control-queue drain when the grant arrives.
    // Leave these blocks queued until the probe has been sent (or skipped).
    if (block.capture == capture && capture == this->pending_probe_.load()) {
      return true;
    }
#endif
    if (block.capture == capture && connection == this->connection() && (connection & 1U) != 0 &&
        esp_websocket_client_send_bin(this->client_, reinterpret_cast<const char *>(block.pcm.data()), block.size,
                                      pdMS_TO_TICKS(SEND_TIMEOUT_MS)) != block.size) {
      this->audio_tail_.store(tail + 1, std::memory_order_release);
      return false;
    }
  }
  return true;
}

void ProximitySocket::tx_entry_(void *ctx) {
  static_cast<ProximitySocket *>(ctx)->tx_loop_();
}

void ProximitySocket::tx_loop_() {
  if (esp_websocket_client_start(this->client_) != ESP_OK) {
    ESP_LOGE(TAG, "Could not start WebSocket client");
  }
  while (true) {
    ulTaskNotifyTake(pdTRUE, portMAX_DELAY);
    if (this->restart_requested_.exchange(false)) {
      esp_websocket_client_stop(this->client_);
      if (esp_websocket_client_start(this->client_) != ESP_OK) {
        ESP_LOGE(TAG, "Could not restart WebSocket client");
      }
    }
    TxMessage *entry;
    while (xQueueReceive(this->tx_queue_, &entry, 0) == pdPASS) {
      std::unique_ptr<TxMessage> message(entry);
#ifdef USE_PROXIMITY_WAKE_PROBE
      if (message->probe_pcm != nullptr) {
        const bool sent = message->connection != this->connection() || this->send_probe_(*message);
        if (auto capture = message->probe_capture; capture != 0) {
          this->pending_probe_.compare_exchange_strong(capture, 0);
        }
        if (!sent) {
          this->restart();
          break;
        }
        continue;
      }
#endif
      if (message->connection != this->connection()) {
        continue;
      }
      if (message->flush_capture != 0) {
        auto capture = message->flush_capture;
        if (capture != this->capture_.load()) {
          continue;
        }
        const bool sent = this->send_audio_(message->connection);
        if (!this->capture_.compare_exchange_strong(capture, 0)) {
          continue;  // Key1 cancelled while the final audio was in flight.
        }
        if (!sent) {
          this->restart();
          break;
        }
      }
      if (message->connection == this->connection() &&
          esp_websocket_client_send_text(this->client_, message->text.data(), message->text.size(),
                                         pdMS_TO_TICKS(SEND_TIMEOUT_MS)) != static_cast<int>(message->text.size())) {
        this->restart();
        break;
      }
    }
    if (!this->send_audio_(this->connection())) {
      this->restart();
    }
  }
}

void ProximitySocket::event_(void *ctx, esp_event_base_t, int32_t event, void *data) {
  auto *self = static_cast<ProximitySocket *>(ctx);
  if (event == WEBSOCKET_EVENT_CONNECTED) {
    // Each connection epoch fences messages from a previous TLS session.
    self->connection_.fetch_or(1U);
    ESP_LOGD(TAG, "WebSocket connected");
  } else if (event == WEBSOCKET_EVENT_DISCONNECTED || event == WEBSOCKET_EVENT_CLOSED ||
             event == WEBSOCKET_EVENT_FINISH) {
    self->disconnect_();
    self->fragment_.reset();
    self->fragment_size_ = 0;
  } else if (event == WEBSOCKET_EVENT_DATA) {
    self->receive_fragment_(*static_cast<esp_websocket_event_data_t *>(data));
  }
}

void ProximitySocket::receive_fragment_(const esp_websocket_event_data_t &data) {
  constexpr uint8_t TEXT = 0x01;
  constexpr uint8_t CONTINUATION = 0x00;
  const auto connection = this->connection();
  if ((connection & 1U) == 0 || (data.op_code != TEXT && data.op_code != CONTINUATION)) {
    return;
  }
  if (data.payload_offset == 0) {
    if (data.op_code == TEXT) {
      this->fragment_.reset();
      this->fragment_size_ = 0;
    } else if (!this->fragment_) {
      return;
    }
    this->frame_offset_ = this->fragment_size_;
    if (data.payload_len < 0 || (data.op_code == TEXT && data.payload_len == 0) ||
        static_cast<size_t>(data.payload_len) > MAX_MESSAGE_BYTES - this->frame_offset_) {
      ESP_LOGW(TAG, "Invalid or oversized WebSocket message");
      this->restart();
      return;
    }
    // A fragmented message can end with a continuation carrying no bytes.
    if (data.payload_len > 0) {
      this->fragment_size_ += data.payload_len;
      auto *previous = this->fragment_.release();
      auto *next = static_cast<uint8_t *>(
          heap_caps_realloc(previous, this->fragment_size_, MALLOC_CAP_SPIRAM | MALLOC_CAP_8BIT));
      if (next == nullptr) {
        heap_caps_free(previous);
        this->restart();
        return;
      }
      this->fragment_.reset(next);
    }
  }
  if (!this->fragment_ || data.payload_offset < 0 || data.data_len < 0 ||
      data.payload_offset > data.payload_len || data.data_len > data.payload_len - data.payload_offset ||
      this->frame_offset_ + static_cast<size_t>(data.payload_len) != this->fragment_size_) {
    this->restart();
    return;
  }
  if (data.data_len != 0) {
    memcpy(this->fragment_.get() + this->frame_offset_ + data.payload_offset, data.data_ptr, data.data_len);
  }
  if (data.fin && data.payload_offset + data.data_len == data.payload_len) {
    const RxMessage message{connection, this->fragment_.release(), this->fragment_size_};
    this->fragment_size_ = 0;
    if (xQueueSend(this->rx_queue_, &message, 0) != pdPASS) {
      heap_caps_free(message.data);
      ESP_LOGW(TAG, "WebSocket receive queue overflow");
      this->restart();
    }
  }
}

}  // namespace esphome::proximity_wake

#endif
