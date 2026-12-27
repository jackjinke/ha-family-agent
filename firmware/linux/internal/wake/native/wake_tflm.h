#pragma once

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct wake_tflm_ctx wake_tflm_ctx_t;

typedef struct wake_tflm_step {
    int8_t features[40];
    uint8_t has_score;
    uint8_t heads;
    uint8_t scores[3];
} wake_tflm_step_t;

int wake_tflm_create(const uint8_t *model_bytes, size_t model_len, size_t arena_bytes,
                     wake_tflm_ctx_t **out_ctx, int *out_heads, char *err_buf, size_t err_cap);

void wake_tflm_reset(wake_tflm_ctx_t *ctx);

/*
 * Feeds 16 kHz mono int16 PCM through the exact ESPHome microWakeWord audio frontend
 * and TFLite Micro streaming interpreter. Writes up to max_steps feature/score records
 * into out_steps and sets *out_count. Returns 0 on success.
 */
int wake_tflm_process(wake_tflm_ctx_t *ctx, const int16_t *pcm, size_t num_samples,
                      wake_tflm_step_t *out_steps, size_t max_steps, size_t *out_count,
                      char *err_buf, size_t err_cap);

void wake_tflm_destroy(wake_tflm_ctx_t *ctx);

#ifdef __cplusplus
}
#endif
