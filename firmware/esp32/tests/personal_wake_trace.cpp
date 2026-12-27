#include <algorithm>
#include <array>
#include <cassert>
#include <cmath>
#include <cstdio>
#include <limits>

#include "../components/wake_heads/personal_wake.h"

using esphome::wake_heads::PersonalWake;

namespace {
using Bank = std::array<uint8_t, 2 * PersonalWake::RECORD_BYTES>;
using Frame = std::array<int8_t, 40>;

// Two disjoint frequency pairs: fading out the first must not synthesize the second.
Frame frame(int sign, int pair) {
  Frame f{};
  f[4 * pair] = f[4 * pair + 1] = 48 * sign;
  f[4 * pair + 2] = f[4 * pair + 3] = -48 * sign;
  return f;
}

Bank make_bank(float first, float second) {
  Bank bank{};
  for (int t = 0; t < 16; ++t) {
    const int sign = t < 8 ? 1 : -1;
    for (int i = 0; i < 2; ++i) {
      const int band = i * PersonalWake::TEMPLATE_BYTES + t * 20 + i * 2;
      bank[band] = sign * 64;
      bank[band + 1] = -bank[band];
    }
  }
  const float cutoffs[]{first, second};
  std::memcpy(bank.data() + 2 * PersonalWake::TEMPLATE_BYTES, cutoffs, sizeof(cutoffs));
  return bank;
}

int feed(PersonalWake &matcher, int sign, int frames, int pair = 0) {
  auto x = frame(sign, pair);
  int hit = 0;
  for (int i = 0; i < frames; ++i) {
    if (const int cutoff = matcher.push(x.data())) {
      assert(hit == 0);  // No duplicate grant while the same match persists.
      hit = cutoff;
    }
  }
  return hit;
}
}  // namespace

int main() {
  PersonalWake matcher;
  const auto bank = make_bank(.85f, .95f);
  assert(matcher.configure(bank.data(), bank.size()));
  assert(!feed(matcher, 1, 45));
  assert(!feed(matcher, -1, 44));
  assert(feed(matcher, -1, 4) == int(.85f * 255));
  assert(!feed(matcher, 0, 150));
  matcher.reset();
  assert(!feed(matcher, 1, 45, 1));
  assert(feed(matcher, -1, 45, 1) == int(.95f * 255));
  matcher.reset();
  assert(!feed(matcher, 1, 47));
  matcher.reset();  // Muting or dropping audio in the middle of a stride.
  assert(!feed(matcher, -1, 45));
  assert(!feed(matcher, -1, 180));  // A single loud, steady band is not a phrase.
  assert(!matcher.configure(bank.data(), bank.size() - 1));
  assert(!feed(matcher, 1, 45) && !feed(matcher, -1, 45));
  for (float invalid : {0.f, 1.f, -1.f, std::numeric_limits<float>::quiet_NaN()}) {
    const auto rejected = make_bank(.8f, invalid);
    assert(!matcher.configure(rejected.data(), rejected.size()));
  }
  std::printf("Template thresholds, stride, rearm, discontinuity and revocation passed (%zu B state)\n", sizeof(matcher));
}
