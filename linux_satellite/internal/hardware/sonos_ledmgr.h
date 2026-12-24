#ifndef FAMILY_AGENT_SONOS_LEDMGR_H
#define FAMILY_AGENT_SONOS_LEDMGR_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct sonos_ledmgr_ctx sonos_ledmgr_ctx_t;

typedef struct {
    uint32_t r;
    uint32_t g;
    uint32_t b;
    uint32_t hold_time;
    uint32_t fade;
} sonos_ledmgr_step_t;

typedef struct {
    uint32_t cksum;
    uint32_t flags;
    uint32_t repeats;
    uint32_t num_steps;
    uint32_t led_ids;
    uint32_t steps_count;
    sonos_ledmgr_step_t steps[8];
} sonos_ledmgr_pattern_req_t;

/* Opens Sonos libsonos_dsmf_sonos-led-manager_c.so.1 via dlopen and connects to sonosledmgrd. */
int sonos_ledmgr_open(
    const char *lib_path,
    sonos_ledmgr_ctx_t **out_ctx,
    char *err_buf,
    size_t err_cap
);

/* Sends a custom LED pattern to sonosledmgrd (reconnecting once if disconnected). */
int sonos_ledmgr_execute_pattern(
    sonos_ledmgr_ctx_t *ctx,
    const sonos_ledmgr_pattern_req_t *req,
    char *err_buf,
    size_t err_cap
);

/* Restores stock dim-white baseline pattern, disconnects DSMF client, and closes library. */
void sonos_ledmgr_close(sonos_ledmgr_ctx_t *ctx, int restore_stock);

#ifdef __cplusplus
}
#endif

#endif /* FAMILY_AGENT_SONOS_LEDMGR_H */
