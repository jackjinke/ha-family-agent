#include <cstdio>
#include <cstdlib>
#include <initializer_list>

#include "../components/proximity_wake/command_vad.h"
#include "../components/wake_heads/wake_decision.h"

using esphome::wake_heads::Route;
using esphome::wake_heads::Scores;
using esphome::wake_heads::WakeDecision;

namespace {

struct Step {
  Scores scores;
  Route expected{Route::NONE};
  bool gentle{false};
  uint8_t cutoff{0};
};

void trace(const char *scenario, std::initializer_list<Step> steps) {
  WakeDecision stream({220, 210, 180, 115});
  const char *names[] = {"quiet", "general", "child", "candidate", "vetoed"};
  int index = 0;
  for (const auto &step : steps) {
    const auto result = stream.push(step.scores);
    std::printf("%s %2d [%3u %3u %3u] -> %s%s\n", scenario, ++index, step.scores[0], step.scores[1],
                step.scores[2], names[int(result.route)], result.gentle ? " gentle" : "");
    if (result.route != step.expected || result.gentle != step.gentle || result.cutoff != step.cutoff) {
      std::fprintf(stderr, "Expected %s (gentle=%d, cutoff=%u)\n", names[int(step.expected)], step.gentle,
                   step.cutoff);
      std::exit(1);
    }
  }
}

}  // namespace

int main() {
  trace("strict mean", {{{220, 0, 180}}, {{220, 0, 180}}, {{220, 0, 180}},
                        {{220, 0, 180}, Route::CANDIDATE, false, 115},
                        {{221, 0, 180}, Route::GENERAL, false, 220}});
  trace("child only", {{{0, 211, 0}}, {{0, 211, 0}}, {{0, 211, 0}}, {{0, 211, 0}, Route::CHILD, true, 210}});
  trace("overlap", {{{221, 211, 0}}, {{221, 211, 0}}, {{221, 211, 0}}, {{221, 211, 0}, Route::GENERAL, true, 220}});
  trace("veto then allow", {{{255, 255, 181}}, {{255, 255, 181}}, {{255, 255, 181}},
                             {{255, 255, 181}, Route::VETOED, false, 115},
                             {{255, 255, 177}, Route::GENERAL, true, 220}});
  trace("veto averages", {{{250, 0, 255}}, {{250, 0, 255}}, {{250, 0, 255}},
                           {{250, 0, 0}, Route::VETOED, false, 115},
                           {{250, 0, 255}, Route::NONE},
                           {{250, 0, 0}, Route::GENERAL, false, 220}});
  trace("spike alone", {{{255, 255, 181}}, {{0, 0, 0}}, {{0, 0, 0}}, {{0, 0, 0}}});
  trace("child near miss", {{{0, 115, 0}}, {{0, 115, 0}}, {{0, 115, 0}}, {{0, 115, 0}},
                            {{0, 116, 0}, Route::CANDIDATE, false, 115}, {{0, 117, 0}}});
  trace("rearm", {{{250, 0, 0}}, {{250, 0, 0}}, {{250, 0, 0}}, {{250, 0, 0}, Route::GENERAL, false, 220},
                   {{250, 0, 0}}, {{0, 0, 0}}, {{0, 0, 0}}, {{0, 0, 0}}, {{0, 0, 0}},
                   {{250, 0, 0}}, {{250, 0, 0}, Route::CANDIDATE, false, 115}, {{250, 0, 0}},
                   {{250, 0, 0}, Route::GENERAL, false, 220}});
  using esphome::proximity_wake::command_vad;
  const auto standard = command_vad(false);
  const auto gentle = command_vad(true);
  std::printf("VAD standard/gentle: end %u/%u ms, pause %u/%u ms, absolute onset %.1f/%.1f dBFS\n",
              standard.end_windows(1100) * 20, gentle.end_windows(1100) * 20,
              standard.wake_pause * 20, gentle.wake_pause * 20, standard.onset_minimum, gentle.onset_minimum);
  if (standard.end_windows(1100) != 55 || gentle.end_windows(1100) != 80 || gentle.end_windows(2000) != 100 ||
      gentle.wake_pause <= standard.wake_pause || gentle.wake_pause_max <= standard.wake_pause_max ||
      gentle.onset_minimum >= standard.onset_minimum || gentle.onset_margin >= standard.onset_margin ||
      gentle.keep_minimum >= standard.keep_minimum || gentle.keep_margin >= standard.keep_margin) {
    return 1;
  }
}
