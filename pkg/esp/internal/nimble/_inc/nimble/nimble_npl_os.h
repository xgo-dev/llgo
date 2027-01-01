#ifndef _NIMBLE_NPL_OS_H_
#define _NIMBLE_NPL_OS_H_

#include <stdint.h>
#include <stdbool.h>
#include <stddef.h>

#ifdef __cplusplus
extern "C" {
#endif

#define BLE_NPL_OS_ALIGNMENT  4
#define BLE_NPL_TIME_FOREVER  UINT32_MAX

typedef uint32_t ble_npl_time_t;
typedef int32_t  ble_npl_stime_t;

struct ble_npl_event {
    uint8_t queued;
    void (*fn)(struct ble_npl_event *ev);
    void *arg;
    struct ble_npl_event *next;
};

struct ble_npl_eventq {
    struct ble_npl_event *head;
    struct ble_npl_event *tail;
};

struct ble_npl_callout {
    struct ble_npl_event ev;
    struct ble_npl_eventq *evq;
    uint32_t expire_ticks;
    uint8_t active;
    uint8_t registered;
    struct ble_npl_callout *next;
};

struct ble_npl_mutex {
    void *owner;
    uint32_t count;
};

struct ble_npl_sem {
    volatile uint32_t count;
};

void ble_npl_callout_deinit(struct ble_npl_callout *co);
void ble_npl_callout_poll(void);

static inline void ble_npl_event_deinit(struct ble_npl_event *ev) {
    if (ev) {
        ev->queued = 0;
        ev->fn = NULL;
        ev->arg = NULL;
        ev->next = NULL;
    }
}

/* Helper inline functions expected by some NimBLE sources */
static inline void *ble_npl_get_event_arg(struct ble_npl_event *ev) {
    return ev ? ev->arg : NULL;
}

#ifdef __cplusplus
}
#endif

#endif /* _NIMBLE_NPL_OS_H_ */
