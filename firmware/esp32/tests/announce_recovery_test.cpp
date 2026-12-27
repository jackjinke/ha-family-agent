#include <cassert>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <deque>
#include <string>
#include <vector>

#include "esphome/core/hal.h"
#include "../components/proximity_wake/proximity_wake.h"

namespace esphome::proximity_wake {

namespace {
struct FakeSocketState {
  std::atomic<uint32_t> *conn_ptr{nullptr};
  std::deque<std::string> rx;
  std::vector<std::string> tx;
  int restarts{0};
};
FakeSocketState g_sock;
}  // namespace

bool ProximitySocket::start(const char *, const char *, const std::string &, const char *, const char *) {
  g_sock.conn_ptr = &this->connection_;
  this->connection_.store(1);  // Odd = connected.
  return true;
}

bool ProximitySocket::send(std::string message, uint32_t) {
  g_sock.tx.push_back(std::move(message));
  return true;
}

bool ProximitySocket::receive(AudioBytes &data, size_t &size, uint32_t connection) {
  if (this->connection_.load() != connection || g_sock.rx.empty()) {
    return false;
  }
  const std::string msg = std::move(g_sock.rx.front());
  g_sock.rx.pop_front();
  auto *buf = static_cast<uint8_t *>(heap_caps_malloc(msg.size(), MALLOC_CAP_8BIT));
  std::memcpy(buf, msg.data(), msg.size());
  data.reset(buf);
  size = msg.size();
  return true;
}

void ProximitySocket::restart() {
  ++g_sock.restarts;
  this->connection_.fetch_add(1);
}

bool ProximitySocket::push_audio(uint32_t, const uint8_t *, size_t) { return true; }

}  // namespace esphome::proximity_wake

using esphome::microphone::Microphone;
using esphome::proximity_wake::ProximityWake;
using esphome::speaker::Speaker;
using esphome::test_clock::now_ms;

namespace {

std::string make_wav_b64(size_t pcm_bytes) {
  std::vector<uint8_t> wav(44 + pcm_bytes, 0);
  auto put16 = [&](size_t off, uint16_t v) {
    wav[off] = v & 0xFF;
    wav[off + 1] = (v >> 8) & 0xFF;
  };
  auto put32 = [&](size_t off, uint32_t v) {
    for (int i = 0; i < 4; ++i) wav[off + i] = (v >> (8 * i)) & 0xFF;
  };
  std::memcpy(&wav[0], "RIFF", 4);
  put32(4, static_cast<uint32_t>(36 + pcm_bytes));
  std::memcpy(&wav[8], "WAVEfmt ", 8);
  put32(16, 16);
  put16(20, 1);      // PCM
  put16(22, 1);      // mono
  put32(24, 16000);  // sample rate
  put32(28, 32000);  // byte rate
  put16(32, 2);      // block align
  put16(34, 16);     // bits per sample
  std::memcpy(&wav[36], "data", 4);
  put32(40, static_cast<uint32_t>(pcm_bytes));

  static constexpr char kTab[] = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
  std::string out;
  out.reserve(((wav.size() + 2) / 3) * 4);
  for (size_t i = 0; i < wav.size(); i += 3) {
    uint32_t v = static_cast<uint32_t>(wav[i]) << 16;
    if (i + 1 < wav.size()) v |= static_cast<uint32_t>(wav[i + 1]) << 8;
    if (i + 2 < wav.size()) v |= wav[i + 2];
    out.push_back(kTab[(v >> 18) & 0x3F]);
    out.push_back(kTab[(v >> 12) & 0x3F]);
    out.push_back(i + 1 < wav.size() ? kTab[(v >> 6) & 0x3F] : '=');
    out.push_back(i + 2 < wav.size() ? kTab[v & 0x3F] : '=');
  }
  return out;
}

bool near(float a, float b) { return std::fabs(a - b) < 1e-4f; }

struct Harness {
  Microphone mic;
  Speaker spk;
  ProximityWake pw;
  int announce_starts{0};
  int playback_starts{0};
  int playback_stops{0};
  int turn_idles{0};

  void init(uint32_t t0, float vol) {
    esphome::proximity_wake::g_sock = {};
    now_ms() = t0;
    spk = Speaker{};
    spk.volume = vol;
    mic.stopped_ = true;
    pw.set_url("wss://192.0.2.10:8443/ws/node");
    pw.set_node_id("node_test");
    pw.set_microphone(&mic);
    pw.set_speaker(&spk);
    pw.get_on_announce_start_trigger()->add_callback([this]() { ++announce_starts; });
    pw.get_on_playback_start_trigger()->add_callback([this]() { ++playback_starts; });
    pw.get_on_playback_stop_trigger()->add_callback([this]() { ++playback_stops; });
    pw.get_on_turn_idle_trigger()->add_callback([this]() { ++turn_idles; });
    pw.setup();
    pw.loop();  // Connects and sends hello.
    push(R"({"type":"hello_ack","node_id":"node_test"})");
    pw.loop();  // Marks hello_acked_ so claim_wake is permitted when idle.
    esphome::proximity_wake::g_sock.tx.clear();
  }

  void push(const std::string &json) { esphome::proximity_wake::g_sock.rx.push_back(json); }
  const std::vector<std::string> &tx() const { return esphome::proximity_wake::g_sock.tx; }
};

bool has_ack(const std::vector<std::string> &tx, const char *id, const char *status) {
  for (const auto &m : tx) {
    if (m.find("\"type\":\"announce_ack\"") != std::string::npos &&
        m.find(std::string("\"announce_id\":\"") + id + "\"") != std::string::npos &&
        m.find(std::string("\"status\":\"") + status + "\"") != std::string::npos) {
      return true;
    }
  }
  return false;
}

}  // namespace

int main() {
  const std::string wav320 = make_wav_b64(320);

  // 1. Normal attenuated announcement completes, restores volume, and returns idle.
  {
    Harness h;
    h.init(1000, 0.6f);
    h.push(R"({"type":"announce_start","announce_id":"a1","volume_pct":50})");
    h.push(R"({"type":"announce_audio","announce_id":"a1","format":"wav","sample_rate":16000,"audio_b64":")" + wav320 + R"("})");
    h.push(R"({"type":"announce_end","announce_id":"a1"})");
    for (int i = 0; i < 6; ++i) h.pw.loop();
    assert(!h.pw.is_active());
    assert(h.pw.permits_rearm());
    assert(near(h.spk.volume, 0.6f));
    assert(h.spk.bytes_written == 320);
    assert(h.spk.finish_calls == 1);
    assert(h.spk.stop_calls == 1);
    assert(h.announce_starts == 1 && h.playback_stops == 1 && h.turn_idles == 1);
    assert(has_ack(h.tx(), "a1", "confirmed_completed"));
  }

  // 2. Missing announce_end after audio chunk (across uint32_t millis rollover):
  //    stays active at 7999 ms, then recovers at 8000 ms (stops speaker, restores volume, unblocks wake).
  {
    Harness h;
    h.init(0xFFFFFF00u, 0.5f);
    h.push(R"({"type":"announce_start","announce_id":"a2","volume_pct":25})");
    h.push(R"({"type":"announce_audio","announce_id":"a2","format":"wav","sample_rate":16000,"audio_b64":")" + wav320 + R"("})");
    h.pw.loop();
    assert(h.pw.is_announcing());
    assert(near(h.spk.volume, 0.125f));
    // Wait past the 200 ms single-chunk pre-buffer so speaker opens and plays the chunk.
    now_ms() += 250;
    h.pw.loop();  // Opens speaker.
    h.pw.loop();  // Writes 320 bytes, refreshing last activity at t0 + 250.
    assert(h.spk.bytes_written == 320);
    assert(h.playback_starts == 1 && h.spk.stop_calls == 0);
    const uint32_t last_activity = now_ms();

    now_ms() = last_activity + 7999;
    h.pw.loop();
    assert(h.pw.is_announcing());
    assert(near(h.spk.volume, 0.125f));
    assert(h.spk.stop_calls == 0 && h.turn_idles == 0);

    now_ms() = last_activity + 8000;
    h.pw.loop();
    assert(!h.pw.is_active());
    assert(h.pw.permits_rearm());
    assert(near(h.spk.volume, 0.5f));
    assert(h.spk.stop_calls == 1 && h.spk.stopped);
    assert(h.playback_stops == 1 && h.turn_idles == 1);
    assert(has_ack(h.tx(), "a2", "failed"));
    assert(h.pw.claim_wake("Hey Agent"));  // Wake is no longer blocked.
  }

  // 3. Missing announce_end with zero audio chunks still restores volume and triggers turn_idle.
  {
    Harness h;
    h.init(5000, 0.5f);
    h.push(R"({"type":"announce_start","announce_id":"a3","volume_pct":40})");
    h.pw.loop();
    assert(h.pw.is_announcing() && near(h.spk.volume, 0.2f));
    now_ms() = 5000 + 8000;
    h.pw.loop();
    assert(!h.pw.is_active());
    assert(near(h.spk.volume, 0.5f));
    assert(h.spk.start_calls == 0 && h.spk.stop_calls == 0);
    assert(h.turn_idles == 1);
    assert(has_ack(h.tx(), "a3", "failed"));
  }

  // 4. Hung speaker drain after announce_end recovers once inactivity exceeds 8000 ms.
  {
    Harness h;
    h.init(1000, 0.6f);
    h.spk.auto_stop_on_finish = false;
    h.push(R"({"type":"announce_start","announce_id":"a4","volume_pct":50})");
    h.push(R"({"type":"announce_audio","announce_id":"a4","format":"wav","sample_rate":16000,"audio_b64":")" + wav320 + R"("})");
    h.push(R"({"type":"announce_end","announce_id":"a4"})");
    for (int i = 0; i < 6; ++i) h.pw.loop();
    assert(h.pw.is_announcing() && h.spk.finish_calls == 1 && !h.spk.stopped);
    now_ms() += 8000;
    h.pw.loop();
    assert(!h.pw.is_active());
    assert(near(h.spk.volume, 0.6f));
    assert(h.spk.stop_calls == 1 && h.spk.stopped);
    assert(h.playback_stops == 1 && h.turn_idles == 1);
    assert(has_ack(h.tx(), "a4", "failed"));
  }

  // 5. Hub-initiated announce_end(cancelled=true) stops immediately without spurious announce_ack.
  {
    Harness h;
    h.init(2000, 0.6f);
    h.push(R"({"type":"announce_start","announce_id":"a5","volume_pct":50})");
    h.push(R"({"type":"announce_audio","announce_id":"a5","format":"wav","sample_rate":16000,"audio_b64":")" + wav320 + R"("})");
    h.pw.loop();
    now_ms() += 250;
    h.pw.loop();
    h.pw.loop();
    assert(h.pw.is_announcing() && h.spk.bytes_written == 320);
    h.push(R"({"type":"announce_end","announce_id":"a5","cancelled":true})");
    h.pw.loop();
    assert(!h.pw.is_active());
    assert(near(h.spk.volume, 0.6f));
    assert(h.spk.stop_calls == 1 && h.spk.stopped);
    assert(h.playback_stops == 1 && h.turn_idles == 1);
    assert(h.tx().empty());
  }

  // 6. Steady DMA progress across > 8000 ms does not falsely trigger the watchdog.
  {
    Harness h;
    h.init(1000, 0.6f);
    h.spk.max_write = 64;
    h.push(R"({"type":"announce_start","announce_id":"a6","volume_pct":50})");
    h.push(R"({"type":"announce_audio","announce_id":"a6","format":"wav","sample_rate":16000,"audio_b64":")" + wav320 + R"("})");
    h.pw.loop();
    now_ms() += 250;
    h.pw.loop();  // Opens speaker.
    for (int step = 0; step < 5; ++step) {
      now_ms() += 4000;
      h.pw.loop();
      assert(h.pw.is_announcing());
    }
    assert(h.spk.bytes_written == 320);
    h.push(R"({"type":"announce_end","announce_id":"a6"})");
    h.pw.loop();
    assert(!h.pw.is_active() && near(h.spk.volume, 0.6f));
    assert(has_ack(h.tx(), "a6", "confirmed_completed"));
  }

  // 7. Candidate wake with wake_grant.verified=true plays wake_ack on WAKE_ONLY; unverified candidate stays silent_ack.
  {
    const uint8_t cue_pcm[320]{};
    const uint8_t silence[640]{};  // 20 ms of 16 kHz mono PCM16 silence.
    auto run_candidate_wake_only = [&](bool verified) -> std::string {
      Harness h;
      h.init(1000, 0.6f);
      h.pw.add_local_cue("wake_ack", cue_pcm, sizeof(cue_pcm));
      assert(h.pw.claim_wake("Hey Agent", false, true));
      std::string grant = R"({"type":"wake_grant","claim_id":1,"lease_id":"L1","generation":2,"ttl_ms":30000,"turn_id":"T1")";
      if (verified) grant += R"(,"verified":true)";
      grant += "}";
      h.push(grant);
      h.pw.loop();
      assert(h.pw.was_candidate_wake());
      // Feed 40 x 20ms = 800ms of silence to trigger normal WAKE_ONLY (700ms).
      for (int i = 0; i < 40; ++i) {
        h.pw.feed_audio(silence, sizeof(silence));
      }
      h.pw.loop();
      for (const auto &msg : h.tx()) {
        if (msg.find(R"("type":"audio_end")") != std::string::npos) return msg;
      }
      return "";
    };

    const std::string verified_end = run_candidate_wake_only(true);
    assert(!verified_end.empty());
    assert(verified_end.find(R"("wake_only":true)") != std::string::npos);
    assert(verified_end.find(R"("local_ack_played":true)") != std::string::npos);
    assert(verified_end.find(R"("silent_ack":true)") == std::string::npos);

    const std::string unverified_end = run_candidate_wake_only(false);
    assert(!unverified_end.empty());
    assert(unverified_end.find(R"("wake_only":true)") != std::string::npos);
    assert(unverified_end.find(R"("silent_ack":true)") != std::string::npos);
    assert(unverified_end.find(R"("local_ack_played":true)") == std::string::npos);
  }

  std::puts("Firmware announce recovery tests passed (7/7)");
  return 0;
}
