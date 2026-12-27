#define _GNU_SOURCE
#include "sonos_ledmgr.h"

#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

_Static_assert(sizeof(sonos_ledmgr_step_t) == 0x14, "sonos_ledmgr_step_t must be 20 bytes");
_Static_assert(sizeof(sonos_ledmgr_pattern_req_t) == 0xb8, "sonos_ledmgr_pattern_req_t must be 0xb8 bytes");

typedef int (*fn_ledmgr_connect)(void *listener);
typedef int (*fn_ledmgr_is_connected)(void);
typedef void (*fn_ledmgr_disconnect)(void);
typedef void (*fn_ledmgr_exec_pattern)(const sonos_ledmgr_pattern_req_t *req);

struct sonos_ledmgr_ctx {
    void *dl;
    fn_ledmgr_connect connect_fn;
    fn_ledmgr_is_connected is_connected_fn;
    fn_ledmgr_disconnect disconnect_fn;
    fn_ledmgr_exec_pattern exec_pattern_fn;
};

static int load_sym(void *dl, const char *name, void **out, char *err_buf, size_t err_cap) {
    dlerror();
    void *p = dlsym(dl, name);
    const char *e = dlerror();
    if (!p || e) {
        snprintf(err_buf, err_cap, "dlsym(%s): %s", name, e ? e : "not found");
        return -1;
    }
    *out = p;
    return 0;
}

int sonos_ledmgr_open(
    const char *lib_path,
    sonos_ledmgr_ctx_t **out_ctx,
    char *err_buf,
    size_t err_cap
) {
    if (!out_ctx) {
        snprintf(err_buf, err_cap, "out_ctx is NULL");
        return -1;
    }
    const char *path = (lib_path && lib_path[0]) ? lib_path : "/lib/libsonos_dsmf_sonos-led-manager_c.so.1";
    sonos_ledmgr_ctx_t *ctx = (sonos_ledmgr_ctx_t *)calloc(1, sizeof(*ctx));
    if (!ctx) {
        snprintf(err_buf, err_cap, "out of memory");
        return -1;
    }

    ctx->dl = dlopen(path, RTLD_NOW | RTLD_LOCAL);
    if (!ctx->dl) {
        snprintf(err_buf, err_cap, "dlopen(%s): %s", path, dlerror());
        free(ctx);
        return -1;
    }

    if (load_sym(ctx->dl, "ledmgr_dsmfclient_connect", (void **)&ctx->connect_fn, err_buf, err_cap) != 0 ||
        load_sym(ctx->dl, "ledmgr_dsmfclient_isConnected", (void **)&ctx->is_connected_fn, err_buf, err_cap) != 0 ||
        load_sym(ctx->dl, "ledmgr_dsmfclient_disconnect", (void **)&ctx->disconnect_fn, err_buf, err_cap) != 0 ||
        load_sym(ctx->dl, "ledmgr_dsmfclient_sync_LedSetLedExecutePattern", (void **)&ctx->exec_pattern_fn, err_buf, err_cap) != 0) {
        dlclose(ctx->dl);
        free(ctx);
        return -1;
    }

    int rc = ctx->connect_fn(NULL);
    if (rc != 1 || ctx->is_connected_fn() != 1) {
        snprintf(err_buf, err_cap, "ledmgr_dsmfclient_connect failed (rc=%d connected=%d)",
                 rc, ctx->is_connected_fn());
        ctx->disconnect_fn();
        dlclose(ctx->dl);
        free(ctx);
        return -1;
    }

    *out_ctx = ctx;
    return 0;
}

int sonos_ledmgr_execute_pattern(
    sonos_ledmgr_ctx_t *ctx,
    const sonos_ledmgr_pattern_req_t *req,
    char *err_buf,
    size_t err_cap
) {
    if (!ctx || !req || req->num_steps == 0 || req->num_steps > 8) {
        snprintf(err_buf, err_cap, "invalid ledmgr pattern request");
        return -1;
    }
    if (ctx->is_connected_fn() != 1) {
        ctx->disconnect_fn();
        int rc = ctx->connect_fn(NULL);
        if (rc != 1 || ctx->is_connected_fn() != 1) {
            snprintf(err_buf, err_cap, "ledmgr reconnect failed (rc=%d)", rc);
            return -1;
        }
    }
    /* Return register of sync_* setter is undefined on this build; rely on isConnected(). */
    ctx->exec_pattern_fn(req);
    return 0;
}

void sonos_ledmgr_close(sonos_ledmgr_ctx_t *ctx, int restore_stock) {
    if (!ctx) {
        return;
    }
    if (restore_stock && ctx->is_connected_fn && ctx->is_connected_fn() == 1 && ctx->exec_pattern_fn) {
        sonos_ledmgr_pattern_req_t stock;
        memset(&stock, 0, sizeof(stock));
        stock.num_steps = 1;
        stock.steps_count = 1;
        stock.steps[0].r = 0x4f;
        stock.steps[0].g = 0x4f;
        stock.steps[0].b = 0x4f;
        stock.steps[0].hold_time = 750;
        stock.steps[0].fade = 300;
        /* Send twice to rotate ledctl's 3-slot pattern queue back to clean baseline. */
        ctx->exec_pattern_fn(&stock);
        ctx->exec_pattern_fn(&stock);
    }
    if (ctx->disconnect_fn) {
        ctx->disconnect_fn();
    }
    if (ctx->dl) {
        dlclose(ctx->dl);
    }
    free(ctx);
}
