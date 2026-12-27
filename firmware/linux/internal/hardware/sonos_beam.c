//go:build linux && cgo

#define _GNU_SOURCE
#include "sonos_beam.h"

#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <math.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <time.h>
#include <unistd.h>

/* ALSA ABI constants for 64-bit Linux libasound.so.2 (zero compile-time libasound-dev dependency). */
typedef struct _snd_pcm snd_pcm_t;
typedef struct _snd_pcm_hw_params snd_pcm_hw_params_t;
typedef unsigned long snd_pcm_uframes_t;
typedef long snd_pcm_sframes_t;

enum {
    ALSA_STREAM_CAPTURE = 1,
    ALSA_ACCESS_RW_INTERLEAVED = 3,
    ALSA_FORMAT_S32_LE = 10,
};

typedef int (*fn_snd_pcm_open)(snd_pcm_t **, const char *, int, int);
typedef int (*fn_snd_pcm_close)(snd_pcm_t *);
typedef int (*fn_snd_pcm_hw_params_malloc)(snd_pcm_hw_params_t **);
typedef void (*fn_snd_pcm_hw_params_free)(snd_pcm_hw_params_t *);
typedef int (*fn_snd_pcm_hw_params_any)(snd_pcm_t *, snd_pcm_hw_params_t *);
typedef int (*fn_snd_pcm_hw_params_set_access)(snd_pcm_t *, snd_pcm_hw_params_t *, int);
typedef int (*fn_snd_pcm_hw_params_set_format)(snd_pcm_t *, snd_pcm_hw_params_t *, int);
typedef int (*fn_snd_pcm_hw_params_set_channels)(snd_pcm_t *, snd_pcm_hw_params_t *, unsigned int);
typedef int (*fn_snd_pcm_hw_params_set_rate_near)(snd_pcm_t *, snd_pcm_hw_params_t *, unsigned int *, int *);
typedef int (*fn_snd_pcm_hw_params_set_period_size_near)(snd_pcm_t *, snd_pcm_hw_params_t *, snd_pcm_uframes_t *, int *);
typedef int (*fn_snd_pcm_hw_params_set_buffer_size_near)(snd_pcm_t *, snd_pcm_hw_params_t *, snd_pcm_uframes_t *);
typedef int (*fn_snd_pcm_hw_params)(snd_pcm_t *, snd_pcm_hw_params_t *);
typedef int (*fn_snd_pcm_prepare)(snd_pcm_t *);
typedef int (*fn_snd_pcm_start)(snd_pcm_t *);
typedef int (*fn_snd_pcm_drop)(snd_pcm_t *);
typedef snd_pcm_sframes_t (*fn_snd_pcm_readi)(snd_pcm_t *, void *, snd_pcm_uframes_t);
typedef const char *(*fn_snd_strerror)(int);

/* Sonos libsveafe.so C ABI (verified on Beam Gen2 S31). */
typedef int (*fn_sve_afe_from_path)(void **out_afe, const char *path, char **err_out);
typedef int (*fn_sve_afe_num_mics)(void *afe, uint64_t *out);
typedef int (*fn_sve_afe_num_drivers)(void *afe, uint64_t *out);
typedef int (*fn_sve_afe_num_inputs)(void *afe, uint64_t *out);
typedef int (*fn_sve_afe_num_outputs)(void *afe, uint64_t *out);
typedef int (*fn_sve_afe_samples_per_frame)(void *afe, uint64_t *out);
typedef int (*fn_sve_afe_process)(void *afe, float *buf, size_t num_inputs, size_t samples_per_frame);
typedef int (*fn_sve_afe_destroy)(void *afe);
typedef void (*fn_sve_afe_destroy_error_string)(char *err);

/* 31-tap linear-phase Hamming-windowed sinc low-pass FIR for 48 kHz -> 16 kHz (fc = 7200 Hz, unity DC gain). */
#define DECIM3_TAPS 31
static float g_decim3_coeffs[DECIM3_TAPS];
static int g_decim3_ready = 0;

static void init_decim3_coeffs(void) {
    if (g_decim3_ready) {
        return;
    }
    const double fc = 7200.0 / 48000.0; /* 0.15 normalized frequency */
    const int half = (DECIM3_TAPS - 1) / 2;
    double sum = 0.0;
    double tmp[DECIM3_TAPS];
    for (int i = 0; i < DECIM3_TAPS; ++i) {
        int n = i - half;
        double h = (n == 0) ? (2.0 * fc) : (sin(2.0 * M_PI * fc * n) / (M_PI * n));
        double w = 0.54 - 0.46 * cos(2.0 * M_PI * i / (DECIM3_TAPS - 1));
        tmp[i] = h * w;
        sum += tmp[i];
    }
    for (int i = 0; i < DECIM3_TAPS; ++i) {
        g_decim3_coeffs[i] = (float)(tmp[i] / sum);
    }
    g_decim3_ready = 1;
}

struct sonos_beam_ctx {
    void *alsa_dl;
    fn_snd_pcm_open pcm_open;
    fn_snd_pcm_close pcm_close;
    fn_snd_pcm_hw_params_malloc hw_malloc;
    fn_snd_pcm_hw_params_free hw_free;
    fn_snd_pcm_hw_params_any hw_any;
    fn_snd_pcm_hw_params_set_access hw_access;
    fn_snd_pcm_hw_params_set_format hw_format;
    fn_snd_pcm_hw_params_set_channels hw_channels;
    fn_snd_pcm_hw_params_set_rate_near hw_rate_near;
    fn_snd_pcm_hw_params_set_period_size_near hw_period_near;
    fn_snd_pcm_hw_params_set_buffer_size_near hw_buffer_near;
    fn_snd_pcm_hw_params hw_apply;
    fn_snd_pcm_prepare pcm_prepare;
    fn_snd_pcm_start pcm_start;
    fn_snd_pcm_drop pcm_drop;
    fn_snd_pcm_readi pcm_readi;
    fn_snd_strerror snd_strerror;

    void *afe_dl;
    fn_sve_afe_from_path afe_from_path;
    fn_sve_afe_num_mics afe_num_mics;
    fn_sve_afe_num_drivers afe_num_drivers;
    fn_sve_afe_num_inputs afe_num_inputs;
    fn_sve_afe_num_outputs afe_num_outputs;
    fn_sve_afe_samples_per_frame afe_samples_per_frame;
    fn_sve_afe_process afe_process;
    fn_sve_afe_destroy afe_destroy;
    fn_sve_afe_destroy_error_string afe_destroy_err;

    snd_pcm_t *ref_pcm;
    snd_pcm_t *mic_pcm;
    void *afe;

    unsigned int mic_rate;
    unsigned int ref_rate;
    unsigned int mic_channels;
    unsigned int ref_channels;
    int ref_map[5];
    float output_scale;

    uint64_t num_mics;
    uint64_t num_drivers;
    uint64_t num_inputs;
    uint64_t num_outputs;
    uint64_t frame_samples;

    int32_t *mic_raw;
    int32_t *ref_raw;
    float *afe_buf;
    float decim_hist[4][DECIM3_TAPS - 1];
    uint64_t xruns;
};

static void set_err(char *buf, size_t cap, const char *fmt, const char *detail) {
    if (!buf || cap == 0) return;
    if (detail) {
        snprintf(buf, cap, fmt, detail);
    } else {
        snprintf(buf, cap, "%s", fmt);
    }
}

static uint64_t monotonic_us(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (uint64_t)ts.tv_sec * 1000000ULL + (uint64_t)(ts.tv_nsec / 1000);
}

static int load_sym(void *dl, const char *name, void **out, char *err_buf, size_t err_cap) {
    *out = dlsym(dl, name);
    if (!*out) {
        set_err(err_buf, err_cap, "dlsym(%s) failed", name);
        return -1;
    }
    return 0;
}

static int open_capture_pcm(sonos_beam_ctx_t *ctx, const char *dev, unsigned int channels,
                            unsigned int req_rate, unsigned int req_period, unsigned int req_buffer,
                            snd_pcm_t **out_pcm, unsigned int *actual_rate, char *err_buf, size_t err_cap) {
    snd_pcm_t *pcm = NULL;
    int rc = ctx->pcm_open(&pcm, dev, ALSA_STREAM_CAPTURE, 0);
    if (rc < 0) {
        snprintf(err_buf, err_cap, "snd_pcm_open(%s): %s", dev, ctx->snd_strerror(rc));
        return rc;
    }
    snd_pcm_hw_params_t *hw = NULL;
    rc = ctx->hw_malloc(&hw);
    if (rc < 0) {
        ctx->pcm_close(pcm);
        snprintf(err_buf, err_cap, "hw_params_malloc(%s): %s", dev, ctx->snd_strerror(rc));
        return rc;
    }
    unsigned int rate = req_rate;
    int dir = 0;
    snd_pcm_uframes_t period = req_period;
    snd_pcm_uframes_t buffer = req_buffer;

    if ((rc = ctx->hw_any(pcm, hw)) < 0 ||
        (rc = ctx->hw_access(pcm, hw, ALSA_ACCESS_RW_INTERLEAVED)) < 0 ||
        (rc = ctx->hw_format(pcm, hw, ALSA_FORMAT_S32_LE)) < 0 ||
        (rc = ctx->hw_channels(pcm, hw, channels)) < 0 ||
        (rc = ctx->hw_rate_near(pcm, hw, &rate, &dir)) < 0 ||
        (rc = ctx->hw_period_near(pcm, hw, &period, &dir)) < 0 ||
        (rc = ctx->hw_buffer_near(pcm, hw, &buffer)) < 0 ||
        (rc = ctx->hw_apply(pcm, hw)) < 0 ||
        (rc = ctx->pcm_prepare(pcm)) < 0) {
        snprintf(err_buf, err_cap, "configure PCM %s (ch=%u rate=%u): %s", dev, channels, req_rate, ctx->snd_strerror(rc));
        ctx->hw_free(hw);
        ctx->pcm_close(pcm);
        return rc;
    }
    ctx->hw_free(hw);
    *out_pcm = pcm;
    *actual_rate = rate;
    return 0;
}

static int read_exact_frames(sonos_beam_ctx_t *ctx, snd_pcm_t *pcm, int32_t *dst, unsigned int channels,
                             snd_pcm_uframes_t frames, int *had_xrun, char *err_buf, size_t err_cap) {
    snd_pcm_uframes_t done = 0;
    while (done < frames) {
        snd_pcm_sframes_t n = ctx->pcm_readi(pcm, dst + (done * channels), frames - done);
        if (n == -EPIPE) {
            *had_xrun = 1;
            return -EPIPE;
        }
        if (n == -EINTR) {
            continue;
        }
        if (n < 0) {
            snprintf(err_buf, err_cap, "snd_pcm_readi failed: %s", ctx->snd_strerror((int)n));
            return (int)n;
        }
        done += (snd_pcm_uframes_t)n;
    }
    return 0;
}

int sonos_beam_open(const sonos_beam_params_t *params, sonos_beam_ctx_t **out_ctx, char *err_buf, size_t err_cap) {
    if (!params || !out_ctx) {
        set_err(err_buf, err_cap, "null params", NULL);
        return -1;
    }
    init_decim3_coeffs();

    if (params->alsa_config_path && params->alsa_config_path[0] != '\0') {
        setenv("ALSA_CONFIG_PATH", params->alsa_config_path, 1);
    }

    sonos_beam_ctx_t *ctx = (sonos_beam_ctx_t *)calloc(1, sizeof(*ctx));
    if (!ctx) {
        set_err(err_buf, err_cap, "out of memory", NULL);
        return -1;
    }
    ctx->mic_channels = params->mic_channels;
    ctx->ref_channels = params->ref_channels;
    memcpy(ctx->ref_map, params->ref_channel_map, sizeof(ctx->ref_map));
    ctx->output_scale = params->output_scale > 0.0f ? params->output_scale : 1.0f;

    /* 1. dlopen libasound.so.2 */
    const char *alsa_path = (params->alsa_lib_path && params->alsa_lib_path[0]) ? params->alsa_lib_path : "/usr/lib/libasound.so.2";
    ctx->alsa_dl = dlopen(alsa_path, RTLD_NOW | RTLD_LOCAL);
    if (!ctx->alsa_dl) {
        snprintf(err_buf, err_cap, "dlopen(%s): %s", alsa_path, dlerror());
        sonos_beam_close(ctx);
        return -1;
    }
    if (load_sym(ctx->alsa_dl, "snd_pcm_open", (void **)&ctx->pcm_open, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_close", (void **)&ctx->pcm_close, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_hw_params_malloc", (void **)&ctx->hw_malloc, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_hw_params_free", (void **)&ctx->hw_free, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_hw_params_any", (void **)&ctx->hw_any, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_hw_params_set_access", (void **)&ctx->hw_access, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_hw_params_set_format", (void **)&ctx->hw_format, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_hw_params_set_channels", (void **)&ctx->hw_channels, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_hw_params_set_rate_near", (void **)&ctx->hw_rate_near, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_hw_params_set_period_size_near", (void **)&ctx->hw_period_near, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_hw_params_set_buffer_size_near", (void **)&ctx->hw_buffer_near, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_hw_params", (void **)&ctx->hw_apply, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_prepare", (void **)&ctx->pcm_prepare, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_start", (void **)&ctx->pcm_start, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_drop", (void **)&ctx->pcm_drop, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_pcm_readi", (void **)&ctx->pcm_readi, err_buf, err_cap) ||
        load_sym(ctx->alsa_dl, "snd_strerror", (void **)&ctx->snd_strerror, err_buf, err_cap)) {
        sonos_beam_close(ctx);
        return -1;
    }

    /* 2. dlopen libsveafe.so and initialize AFE model (requires GLIBC_TUNABLES static TLS surplus). */
    const char *afe_path = (params->afe_lib_path && params->afe_lib_path[0]) ? params->afe_lib_path : "/lib/libsveafe.so";
    ctx->afe_dl = dlopen(afe_path, RTLD_NOW | RTLD_LOCAL);
    if (!ctx->afe_dl) {
        snprintf(err_buf, err_cap, "dlopen(%s): %s (ensure GLIBC_TUNABLES=glibc.rtld.optional_static_tls=65536)", afe_path, dlerror());
        sonos_beam_close(ctx);
        return -1;
    }
    if (load_sym(ctx->afe_dl, "sve_afe_from_path", (void **)&ctx->afe_from_path, err_buf, err_cap) ||
        load_sym(ctx->afe_dl, "sve_afe_num_mics", (void **)&ctx->afe_num_mics, err_buf, err_cap) ||
        load_sym(ctx->afe_dl, "sve_afe_num_drivers", (void **)&ctx->afe_num_drivers, err_buf, err_cap) ||
        load_sym(ctx->afe_dl, "sve_afe_num_inputs", (void **)&ctx->afe_num_inputs, err_buf, err_cap) ||
        load_sym(ctx->afe_dl, "sve_afe_num_outputs", (void **)&ctx->afe_num_outputs, err_buf, err_cap) ||
        load_sym(ctx->afe_dl, "sve_afe_samples_per_frame", (void **)&ctx->afe_samples_per_frame, err_buf, err_cap) ||
        load_sym(ctx->afe_dl, "sve_afe_process", (void **)&ctx->afe_process, err_buf, err_cap) ||
        load_sym(ctx->afe_dl, "sve_afe_destroy", (void **)&ctx->afe_destroy, err_buf, err_cap)) {
        sonos_beam_close(ctx);
        return -1;
    }
    ctx->afe_destroy_err = (fn_sve_afe_destroy_error_string)dlsym(ctx->afe_dl, "sve_afe_destroy_error_string");

    char *afe_err = NULL;
    int rc = ctx->afe_from_path(&ctx->afe, params->afe_model_path, &afe_err);
    if (rc != 0 || !ctx->afe) {
        snprintf(err_buf, err_cap, "sve_afe_from_path(%s) rc=%d: %s",
                 params->afe_model_path, rc, afe_err ? afe_err : "unknown");
        if (afe_err && ctx->afe_destroy_err) ctx->afe_destroy_err(afe_err);
        sonos_beam_close(ctx);
        return -1;
    }
    if (ctx->afe_num_mics(ctx->afe, &ctx->num_mics) != 0 ||
        ctx->afe_num_drivers(ctx->afe, &ctx->num_drivers) != 0 ||
        ctx->afe_num_inputs(ctx->afe, &ctx->num_inputs) != 0 ||
        ctx->afe_num_outputs(ctx->afe, &ctx->num_outputs) != 0 ||
        ctx->afe_samples_per_frame(ctx->afe, &ctx->frame_samples) != 0) {
        set_err(err_buf, err_cap, "failed to query libsveafe dimensions", NULL);
        sonos_beam_close(ctx);
        return -1;
    }
    if (ctx->num_mics != 4 || ctx->num_drivers != 5 || ctx->num_inputs != 9 || ctx->num_outputs != 5 || ctx->frame_samples == 0) {
        snprintf(err_buf, err_cap, "unexpected AFE geometry mics=%llu drv=%llu in=%llu out=%llu frame=%llu",
                 (unsigned long long)ctx->num_mics, (unsigned long long)ctx->num_drivers,
                 (unsigned long long)ctx->num_inputs, (unsigned long long)ctx->num_outputs,
                 (unsigned long long)ctx->frame_samples);
        sonos_beam_close(ctx);
        return -1;
    }

    /* 3. Open reference PCM FIRST (lock-free CM0 bypass hook), then stock mic PCM SECOND. */
    unsigned int ref_period = (unsigned int)ctx->frame_samples;
    unsigned int ref_buffer = ref_period * 4;
    if (open_capture_pcm(ctx, params->ref_device, params->ref_channels, params->ref_rate,
                         ref_period, ref_buffer, &ctx->ref_pcm, &ctx->ref_rate, err_buf, err_cap) != 0) {
        sonos_beam_close(ctx);
        return -1;
    }
    if (ctx->ref_rate != 16000) {
        snprintf(err_buf, err_cap, "reference PCM %s opened at %u Hz instead of 16000 Hz", params->ref_device, ctx->ref_rate);
        sonos_beam_close(ctx);
        return -1;
    }

    if (open_capture_pcm(ctx, params->mic_device, params->mic_channels, params->mic_rate,
                         params->mic_period, params->mic_buffer, &ctx->mic_pcm, &ctx->mic_rate, err_buf, err_cap) != 0) {
        sonos_beam_close(ctx);
        return -1;
    }
    if (ctx->mic_rate != 48000 && ctx->mic_rate != 16000) {
        snprintf(err_buf, err_cap, "mic PCM %s opened at unsupported rate %u Hz (need 48000 or 16000)", params->mic_device, ctx->mic_rate);
        sonos_beam_close(ctx);
        return -1;
    }

    size_t mic_frame_samples = (ctx->mic_rate == 48000) ? (size_t)(ctx->frame_samples * 3) : (size_t)ctx->frame_samples;
    ctx->mic_raw = (int32_t *)calloc(mic_frame_samples * ctx->mic_channels, sizeof(int32_t));
    ctx->ref_raw = (int32_t *)calloc((size_t)ctx->frame_samples * ctx->ref_channels, sizeof(int32_t));
    ctx->afe_buf = (float *)calloc((size_t)(ctx->num_inputs * ctx->frame_samples), sizeof(float));
    if (!ctx->mic_raw || !ctx->ref_raw || !ctx->afe_buf) {
        set_err(err_buf, err_cap, "failed to allocate capture/AFE buffers", NULL);
        sonos_beam_close(ctx);
        return -1;
    }

    /* Start both capture streams back-to-back to keep hardware sample phase tightly aligned. */
    ctx->pcm_start(ctx->ref_pcm);
    ctx->pcm_start(ctx->mic_pcm);

    /* Drain ~192 ms (12 frames) of initial ALSA/AFE startup transient so DC steps never enter wake/VAD. */
    int16_t *warmup = (int16_t *)calloc((size_t)(ctx->num_outputs * ctx->frame_samples), sizeof(int16_t));
    if (warmup) {
        char werr[128];
        for (int i = 0; i < 12; ++i) {
            if (sonos_beam_read_frame(ctx, warmup, NULL, werr, sizeof(werr)) != 0) {
                break;
            }
        }
        ctx->xruns = 0;
        free(warmup);
    }

    *out_ctx = ctx;
    return 0;
}

size_t sonos_beam_frame_samples(const sonos_beam_ctx_t *ctx) {
    return ctx ? (size_t)ctx->frame_samples : 0;
}

size_t sonos_beam_num_outputs(const sonos_beam_ctx_t *ctx) {
    return ctx ? (size_t)ctx->num_outputs : 0;
}

unsigned int sonos_beam_actual_mic_rate(const sonos_beam_ctx_t *ctx) {
    return ctx ? ctx->mic_rate : 0;
}

unsigned int sonos_beam_actual_ref_rate(const sonos_beam_ctx_t *ctx) {
    return ctx ? ctx->ref_rate : 0;
}

static int recover_both_streams(sonos_beam_ctx_t *ctx, char *err_buf, size_t err_cap) {
    ctx->xruns++;
    ctx->pcm_drop(ctx->mic_pcm);
    ctx->pcm_drop(ctx->ref_pcm);
    int rc = ctx->pcm_prepare(ctx->ref_pcm);
    if (rc < 0) {
        snprintf(err_buf, err_cap, "re-prepare ref PCM: %s", ctx->snd_strerror(rc));
        return rc;
    }
    rc = ctx->pcm_prepare(ctx->mic_pcm);
    if (rc < 0) {
        snprintf(err_buf, err_cap, "re-prepare mic PCM: %s", ctx->snd_strerror(rc));
        return rc;
    }
    memset(ctx->decim_hist, 0, sizeof(ctx->decim_hist));
    ctx->pcm_start(ctx->ref_pcm);
    ctx->pcm_start(ctx->mic_pcm);
    return 0;
}

int sonos_beam_read_frame(sonos_beam_ctx_t *ctx, int16_t *out_planes, sonos_beam_stats_t *stats,
                          char *err_buf, size_t err_cap) {
    if (!ctx || !out_planes) {
        set_err(err_buf, err_cap, "null context or output", NULL);
        return -1;
    }
    const size_t N = (size_t)ctx->frame_samples;
    const size_t mic_frames = (ctx->mic_rate == 48000) ? (N * 3) : N;

    for (int attempt = 0; attempt < 3; ++attempt) {
        int xrun = 0;
        int rc1 = read_exact_frames(ctx, ctx->ref_pcm, ctx->ref_raw, ctx->ref_channels, (snd_pcm_uframes_t)N, &xrun, err_buf, err_cap);
        int rc2 = 0;
        if (rc1 == 0) {
            rc2 = read_exact_frames(ctx, ctx->mic_pcm, ctx->mic_raw, ctx->mic_channels, (snd_pcm_uframes_t)mic_frames, &xrun, err_buf, err_cap);
        }
        if (xrun) {
            if (recover_both_streams(ctx, err_buf, err_cap) != 0) {
                return -1;
            }
            continue;
        }
        if (rc1 != 0) return rc1;
        if (rc2 != 0) return rc2;
        break;
    }

    const float inv_s32 = 1.0f / 2147483648.0f;
    double mic_sq[4] = {0};
    double ref_sq[5] = {0};

    /* Fill input planes 0..3 (4 mics at 16 kHz). */
    if (ctx->mic_rate == 48000) {
        const size_t hist_len = DECIM3_TAPS - 1;
        for (size_t ch = 0; ch < 4; ++ch) {
            float *dst = ctx->afe_buf + ch * N;
            float *hist = ctx->decim_hist[ch];
            for (size_t out_i = 0; out_i < N; ++out_i) {
                /* Center index in the combined [hist, mic_raw] buffer is hist_len + out_i*3. */
                float acc = 0.0f;
                size_t end_pos = out_i * 3;
                for (size_t k = 0; k < DECIM3_TAPS; ++k) {
                    /* Sample at (end_pos - k) relative to current block start. */
                    float x;
                    if (end_pos >= k) {
                        x = (float)ctx->mic_raw[(end_pos - k) * 4 + ch] * inv_s32;
                    } else {
                        size_t h_idx = hist_len - (k - end_pos);
                        x = hist[h_idx];
                    }
                    acc += g_decim3_coeffs[k] * x;
                }
                dst[out_i] = acc;
                mic_sq[ch] += (double)acc * (double)acc;
            }
            /* Save tail of current 48 kHz block as history for next block. */
            for (size_t h = 0; h < hist_len; ++h) {
                size_t src_i = mic_frames - hist_len + h;
                hist[h] = (float)ctx->mic_raw[src_i * 4 + ch] * inv_s32;
            }
        }
    } else {
        for (size_t i = 0; i < N; ++i) {
            for (size_t ch = 0; ch < 4; ++ch) {
                float v = (float)ctx->mic_raw[i * 4 + ch] * inv_s32;
                ctx->afe_buf[ch * N + i] = v;
                mic_sq[ch] += (double)v * (double)v;
            }
        }
    }

    /* Fill input planes 4..8 (5 active driver reference channels from 8-ch UL2 capture). */
    for (size_t i = 0; i < N; ++i) {
        const int32_t *frame = ctx->ref_raw + i * ctx->ref_channels;
        for (size_t d = 0; d < 5; ++d) {
            int src_ch = ctx->ref_map[d];
            float v = (float)frame[src_ch] * inv_s32;
            ctx->afe_buf[(4 + d) * N + i] = v;
            ref_sq[d] += (double)v * (double)v;
        }
    }

    uint64_t t0 = monotonic_us();
    int rc = ctx->afe_process(ctx->afe, ctx->afe_buf, (size_t)ctx->num_inputs, N);
    uint64_t t1 = monotonic_us();
    if (rc != 0) {
        snprintf(err_buf, err_cap, "sve_afe_process returned %d", rc);
        return rc;
    }

    /* Convert the 5 planar float32 outputs in ctx->afe_buf[0..5*N) to int16. */
    const float scale = ctx->output_scale;
    for (size_t ch = 0; ch < 5; ++ch) {
        const float *src = ctx->afe_buf + ch * N;
        int16_t *dst = out_planes + ch * N;
        double sq = 0.0;
        float peak = 0.0f;
        for (size_t i = 0; i < N; ++i) {
            float v = src[i] * scale;
            float av = fabsf(v);
            if (av > peak) peak = av;
            sq += (double)v * (double)v;
            if (v > 1.0f) v = 1.0f;
            if (v < -1.0f) v = -1.0f;
            int iv = (int)lrintf(v * 32767.0f);
            if (iv > 32767) iv = 32767;
            if (iv < -32768) iv = -32768;
            dst[i] = (int16_t)iv;
        }
        if (stats) {
            stats->afe_out_rms[ch] = (float)sqrt(sq / (double)N);
            stats->afe_out_peak[ch] = peak;
        }
    }

    if (stats) {
        for (size_t ch = 0; ch < 4; ++ch) {
            stats->raw_mic_rms[ch] = (float)sqrt(mic_sq[ch] / (double)N);
        }
        for (size_t d = 0; d < 5; ++d) {
            stats->ref_rms[d] = (float)sqrt(ref_sq[d] / (double)N);
        }
        stats->afe_proc_us = t1 - t0;
        stats->xruns = ctx->xruns;
    }
    return 0;
}

void sonos_beam_close(sonos_beam_ctx_t *ctx) {
    if (!ctx) return;
    /* Verified teardown order: close mic FIRST, ref SECOND, destroy AFE THIRD. */
    if (ctx->mic_pcm && ctx->pcm_close) {
        ctx->pcm_close(ctx->mic_pcm);
        ctx->mic_pcm = NULL;
    }
    if (ctx->ref_pcm && ctx->pcm_close) {
        ctx->pcm_close(ctx->ref_pcm);
        ctx->ref_pcm = NULL;
    }
    if (ctx->afe && ctx->afe_destroy) {
        ctx->afe_destroy(ctx->afe);
        ctx->afe = NULL;
    }
    free(ctx->mic_raw);
    free(ctx->ref_raw);
    free(ctx->afe_buf);
    if (ctx->afe_dl) dlclose(ctx->afe_dl);
    if (ctx->alsa_dl) dlclose(ctx->alsa_dl);
    free(ctx);
}

int sonos_beam_toggle_micctl(const char *micctl_dev, char *err_buf, size_t err_cap) {
    const char *path = (micctl_dev && micctl_dev[0]) ? micctl_dev : "/dev/micctl";
    int fd = open(path, O_RDWR);
    if (fd < 0) {
        snprintf(err_buf, err_cap, "open(%s): %s", path, strerror(errno));
        return -1;
    }
    unsigned char val = 0; /* 0 = unmuted (MICCTL_SET expects pointer to uint8 value) */
    int rc = ioctl(fd, 0x40000001UL, &val);
    int saved = errno;
    close(fd);
    if (rc < 0) {
        snprintf(err_buf, err_cap, "ioctl(%s, 0x40000001, &0): %s", path, strerror(saved));
        return -1;
    }
    return 0;
}
