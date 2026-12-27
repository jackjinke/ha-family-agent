#pragma once

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct sonos_beam_ctx sonos_beam_ctx_t;

typedef struct sonos_beam_params {
    const char *alsa_lib_path;
    const char *alsa_config_path;
    const char *mic_device;
    const char *ref_device;
    unsigned int mic_rate;       /* 48000 or 16000 */
    unsigned int mic_channels;   /* 4 */
    unsigned int mic_period;     /* e.g. 768 at 48k or 256 at 16k */
    unsigned int mic_buffer;     /* e.g. 3072 at 48k or 1024 at 16k */
    unsigned int ref_rate;       /* 16000 */
    unsigned int ref_channels;   /* 8 */
    int ref_channel_map[5];      /* {0, 2, 3, 4, 5} */
    const char *afe_lib_path;    /* /lib/libsveafe.so */
    const char *afe_model_path;  /* /opt/conf/afe-35-1.nnef.tgz */
    float output_scale;          /* 1.0f default */
} sonos_beam_params_t;

typedef struct sonos_beam_stats {
    float raw_mic_rms[4];
    float ref_rms[5];
    float afe_out_rms[5];
    float afe_out_peak[5];
    uint64_t afe_proc_us;
    uint64_t xruns;
} sonos_beam_stats_t;

int sonos_beam_open(const sonos_beam_params_t *params, sonos_beam_ctx_t **out_ctx, char *err_buf, size_t err_cap);

/* Returns the number of samples per frame (256 at 16 kHz) and output channels (5). */
size_t sonos_beam_frame_samples(const sonos_beam_ctx_t *ctx);
size_t sonos_beam_num_outputs(const sonos_beam_ctx_t *ctx);
unsigned int sonos_beam_actual_mic_rate(const sonos_beam_ctx_t *ctx);
unsigned int sonos_beam_actual_ref_rate(const sonos_beam_ctx_t *ctx);

/*
 * Captures one aligned 16 ms frame (256 samples @ 16 kHz) from ref + mic,
 * downsamples mic 48k->16k if needed, runs libsveafe.so in-place, and writes
 * planar int16 outputs into out_planes[num_outputs * frame_samples].
 */
int sonos_beam_read_frame(sonos_beam_ctx_t *ctx, int16_t *out_planes, sonos_beam_stats_t *stats,
                          char *err_buf, size_t err_cap);

/* Closes mic first, then ref, then destroys AFE handle. */
void sonos_beam_close(sonos_beam_ctx_t *ctx);

/* Toggles hardware mic mute via /dev/micctl ioctl(0x40000001). */
int sonos_beam_toggle_micctl(const char *micctl_dev, char *err_buf, size_t err_cap);

#ifdef __cplusplus
}
#endif
