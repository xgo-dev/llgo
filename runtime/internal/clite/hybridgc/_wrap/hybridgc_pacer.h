/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/*
 * HybridGC Pacer — Go 1.27 mgcpacer decision logic ported to pure C11.
 *
 * This module implements the pure GC pacing control equations from Go's
 * runtime/mgcpacer.go (endCycle, commit, trigger, heapGoalInternal,
 * memoryLimitHeapGoal, startCycle, revise, resetLive) with zero OS or
 * scheduler dependencies so LLGo's 1:1 thread runtime can reuse Go's pacing
 * decisions and validate them differentially against Go's own pacer tests.
 */

#ifndef LLGO_HYBRIDGC_PACER_H
#define LLGO_HYBRIDGC_PACER_H

#include <limits.h>
#include <math.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#ifdef __cplusplus
extern "C" {
#endif

/* Go 1.27 mgcpacer constants */
#define HGC_PACER_BG_UTILIZATION            0.25
#define HGC_PACER_GOAL_UTILIZATION          0.25
#define HGC_PACER_DEFAULT_HEAP_MINIMUM      (4ULL << 20)
#define HGC_PACER_SWEEP_MIN_HEAP_DISTANCE   (1ULL << 20)
#define HGC_PACER_MIN_RUNWAY                (64ULL << 10)
#define HGC_PACER_MEMLIMIT_MIN_HEADROOM     (1ULL << 20)
#define HGC_PACER_MEMLIMIT_HEADROOM_PERCENT 3ULL
#define HGC_PACER_TRIGGER_RATIO_DEN         64ULL
#define HGC_PACER_MIN_TRIGGER_RATIO_NUM     45ULL
#define HGC_PACER_MAX_TRIGGER_RATIO_NUM     61ULL
#define HGC_PACER_MAX_OVERSHOOT             1.1
#define HGC_PACER_MIN_SCAN_WORK_REMAINING   1000LL
#define HGC_PACER_MAX_UTIL_ERROR            0.3
#define HGC_PACER_NO_TRIGGER                UINT64_MAX

typedef struct HGCPacer {
    /* Configuration */
    int32_t gc_percent;
    int64_t memory_limit;
    uint64_t default_heap_minimum;
    uint64_t heap_minimum;

    /* Heap & scan tracking (bytes) */
    uint64_t heap_marked;
    uint64_t heap_live;
    uint64_t heap_scan;
    uint64_t last_heap_scan;
    uint64_t last_stack_scan;
    uint64_t max_stack_scan;
    uint64_t globals_scan;
    int64_t heap_scan_work;
    int64_t stack_scan_work;
    int64_t globals_scan_work;

    /* Memory-limit accounting inputs (bytes) */
    uint64_t mapped_ready;
    uint64_t heap_free;
    uint64_t heap_alloc;

    /* Cycle timing & pacing outputs */
    uint64_t triggered;
    int64_t mark_start_ns;
    int64_t assist_time_ns;
    int64_t idle_mark_time_ns;
    uint64_t gc_percent_heap_goal;
    uint64_t sweep_dist_min_trigger;
    uint64_t runway;
    uint64_t last_heap_goal;

    double cons_mark;
    double last_cons_mark[4];
    double assist_work_per_byte;
    double assist_bytes_per_work;

    int64_t dedicated_mark_workers;
    double fractional_utilization_goal;
} HGCPacer;

/* Exact saturating floor((a * b) / d) in pure 64-bit C11.
 * Avoids __uint128_t division, which lowers to __udivti3 and fails to link on
 * Windows MSVC toolchains without libgcc/compiler-rt 128-bit helpers. */
static inline uint64_t hgc_pacer_mul_div_u64(uint64_t a, uint64_t b, uint64_t d) {
    if (d == 0) {
        return UINT64_MAX;
    }
    if (a == 0 || b == 0) {
        return 0;
    }
    uint64_t qa = a / d;
    uint64_t ra = a % d;
    uint64_t qb = b / d;
    uint64_t rb = b % d;
    if (qa > UINT64_MAX / b) {
        return UINT64_MAX;
    }
    uint64_t term1 = qa * b;
    if (qb != 0 && ra > UINT64_MAX / qb) {
        return UINT64_MAX;
    }
    uint64_t term2 = ra * qb;
    uint64_t term3 = 0;
    if (ra != 0 && rb != 0) {
        if (ra <= UINT64_MAX / rb) {
            term3 = (ra * rb) / d;
        } else {
            uint64_t rem = 0;
            for (int bit = 63; bit >= 0; bit--) {
                term3 <<= 1;
                if (rem >= d - rem) {
                    rem -= d - rem;
                    term3++;
                } else {
                    rem += rem;
                }
                if ((rb >> bit) & 1ULL) {
                    if (rem >= d - ra) {
                        rem -= d - ra;
                        term3++;
                    } else {
                        rem += ra;
                    }
                }
            }
        }
    }
    if (term1 > UINT64_MAX - term2) {
        return UINT64_MAX;
    }
    uint64_t sum = term1 + term2;
    return (sum > UINT64_MAX - term3) ? UINT64_MAX : (sum + term3);
}

static inline int64_t hgc_pacer_u64_to_i64_sat(uint64_t v) {
    return (v > (uint64_t)INT64_MAX) ? INT64_MAX : (int64_t)v;
}

static inline int64_t hgc_pacer_double_to_i64_sat(double v) {
    if (!isfinite(v)) {
        return (v > 0.0) ? INT64_MAX : 0;
    }
    if (v >= 9223372036854775808.0) { /* 2^63 */
        return INT64_MAX;
    }
    if (v <= -9223372036854775808.0) {
        return INT64_MIN;
    }
    return (int64_t)v;
}

static inline uint64_t hgc_pacer_double_to_u64_sat(double v) {
    if (!isfinite(v) || v <= 0.0) {
        return 0;
    }
    if (v >= 18446744073709551616.0) { /* 2^64 */
        return UINT64_MAX;
    }
    return (uint64_t)v;
}

/* Go: gcControllerState.memoryLimitHeapGoal */
static inline uint64_t hgc_pacer_memory_limit_heap_goal(const HGCPacer *p) {
    uint64_t memory_limit = (p->memory_limit > 0) ? (uint64_t)p->memory_limit : 0ULL;
    uint64_t heap_sum = p->heap_free + p->heap_alloc;
    uint64_t non_heap_memory = 0;
    if (heap_sum >= p->heap_free && p->mapped_ready >= heap_sum) {
        non_heap_memory = p->mapped_ready - heap_sum;
    }

    uint64_t overage = 0;
    if (p->mapped_ready > memory_limit) {
        overage = p->mapped_ready - memory_limit;
    }

    if (non_heap_memory >= memory_limit || overage >= memory_limit - non_heap_memory) {
        return p->heap_marked;
    }

    uint64_t goal = memory_limit - (non_heap_memory + overage);
    uint64_t headroom = (goal / 100ULL) * HGC_PACER_MEMLIMIT_HEADROOM_PERCENT;
    if (headroom < HGC_PACER_MEMLIMIT_MIN_HEADROOM) {
        headroom = HGC_PACER_MEMLIMIT_MIN_HEADROOM;
    }
    if (goal < headroom || goal - headroom < headroom) {
        goal = headroom;
    } else {
        goal = goal - headroom;
    }
    if (goal < p->heap_marked) {
        goal = p->heap_marked;
    }
    return goal;
}

/* Go: gcControllerState.heapGoalInternal */
static inline void hgc_pacer_heap_goal_internal(const HGCPacer *p,
                                                uint64_t *out_goal,
                                                uint64_t *out_min_trigger) {
    uint64_t goal = p->gc_percent_heap_goal;
    uint64_t min_trigger = 0;
    uint64_t new_goal = hgc_pacer_memory_limit_heap_goal(p);
    if (new_goal < goal) {
        goal = new_goal;
    } else {
        uint64_t sweep_dist_trigger = p->sweep_dist_min_trigger;
        if (sweep_dist_trigger > goal) {
            goal = sweep_dist_trigger;
        }
        min_trigger = sweep_dist_trigger;
        if (p->triggered != HGC_PACER_NO_TRIGGER &&
            p->triggered <= UINT64_MAX - HGC_PACER_MIN_RUNWAY &&
            goal < p->triggered + HGC_PACER_MIN_RUNWAY) {
            goal = p->triggered + HGC_PACER_MIN_RUNWAY;
        }
    }
    if (out_goal) {
        *out_goal = goal;
    }
    if (out_min_trigger) {
        *out_min_trigger = min_trigger;
    }
}

/* Go: gcControllerState.heapGoal */
static inline uint64_t hgc_pacer_heap_goal(const HGCPacer *p) {
    uint64_t goal = 0;
    hgc_pacer_heap_goal_internal(p, &goal, NULL);
    return goal;
}

/* Go: gcControllerState.trigger */
static inline void hgc_pacer_trigger(const HGCPacer *p,
                                     uint64_t *out_trigger,
                                     uint64_t *out_goal) {
    uint64_t goal = 0;
    uint64_t min_trigger = 0;
    hgc_pacer_heap_goal_internal(p, &goal, &min_trigger);

    if (p->heap_marked >= goal) {
        if (out_trigger) *out_trigger = goal;
        if (out_goal) *out_goal = goal;
        return;
    }

    if (min_trigger < p->heap_marked) {
        min_trigger = p->heap_marked;
    }

    uint64_t growth = goal - p->heap_marked;
    uint64_t trigger_lower_bound =
        (growth / HGC_PACER_TRIGGER_RATIO_DEN) * HGC_PACER_MIN_TRIGGER_RATIO_NUM +
        p->heap_marked;
    if (min_trigger < trigger_lower_bound) {
        min_trigger = trigger_lower_bound;
    }

    uint64_t max_trigger =
        (growth / HGC_PACER_TRIGGER_RATIO_DEN) * HGC_PACER_MAX_TRIGGER_RATIO_NUM +
        p->heap_marked;
    uint64_t default_min = p->default_heap_minimum ? p->default_heap_minimum
                                                   : HGC_PACER_DEFAULT_HEAP_MINIMUM;
    if (goal > default_min && goal - default_min > max_trigger) {
        max_trigger = goal - default_min;
    }
    if (max_trigger < min_trigger) {
        max_trigger = min_trigger;
    }

    uint64_t trigger;
    if (p->runway > goal) {
        trigger = min_trigger;
    } else {
        trigger = goal - p->runway;
    }
    if (trigger < min_trigger) {
        trigger = min_trigger;
    }
    if (trigger > max_trigger) {
        trigger = max_trigger;
    }
    if (trigger > goal) {
        trigger = goal;
    }

    if (out_trigger) *out_trigger = trigger;
    if (out_goal) *out_goal = goal;
}

/* Go: gcControllerState.commit */
static inline void hgc_pacer_commit(HGCPacer *p, bool is_sweep_done) {
    if (is_sweep_done) {
        p->sweep_dist_min_trigger = 0;
    } else {
        uint64_t dist = HGC_PACER_SWEEP_MIN_HEAP_DISTANCE;
        p->sweep_dist_min_trigger =
            (p->heap_live <= UINT64_MAX - dist) ? (p->heap_live + dist) : UINT64_MAX;
    }

    uint64_t gc_percent_heap_goal = UINT64_MAX;
    if (p->gc_percent >= 0) {
        uint64_t scan_base = p->heap_marked + p->last_stack_scan + p->globals_scan;
        uint64_t growth = hgc_pacer_mul_div_u64(scan_base, (uint64_t)p->gc_percent, 100ULL);
        gc_percent_heap_goal = (p->heap_marked <= UINT64_MAX - growth)
                                   ? (p->heap_marked + growth)
                                   : UINT64_MAX;
    }
    if (gc_percent_heap_goal < p->heap_minimum) {
        gc_percent_heap_goal = p->heap_minimum;
    }
    p->gc_percent_heap_goal = gc_percent_heap_goal;

    uint64_t expected_scan = p->last_heap_scan + p->last_stack_scan + p->globals_scan;
    double runway_f =
        (p->cons_mark * (1.0 - HGC_PACER_GOAL_UTILIZATION) / HGC_PACER_GOAL_UTILIZATION) *
        (double)expected_scan;
    p->runway = hgc_pacer_double_to_u64_sat(runway_f);
}

/* Go: gcControllerState.setGCPercent (caller calls hgc_pacer_commit afterward) */
static inline int32_t hgc_pacer_set_gc_percent(HGCPacer *p, int32_t in) {
    int32_t out = p->gc_percent;
    if (in < 0) {
        in = -1;
    }
    uint64_t default_min = p->default_heap_minimum ? p->default_heap_minimum
                                                   : HGC_PACER_DEFAULT_HEAP_MINIMUM;
    if (in >= 0) {
        p->heap_minimum = hgc_pacer_mul_div_u64(default_min, (uint64_t)in, 100ULL);
    } else {
        p->heap_minimum = 0;
    }
    p->gc_percent = in;
    return out;
}

/* Go: gcControllerState.setMemoryLimit (caller calls hgc_pacer_commit afterward) */
static inline int64_t hgc_pacer_set_memory_limit(HGCPacer *p, int64_t in) {
    int64_t out = p->memory_limit;
    if (in >= 0) {
        p->memory_limit = in;
    }
    return out;
}

/* Lock-free pure core of Go's gcControllerState.revise */
static inline void hgc_pacer_revise_from_values(int32_t gc_percent,
                                                uint64_t triggered,
                                                uint64_t heap_goal_u64,
                                                uint64_t scan_work_expected_u64,
                                                uint64_t max_stack_scan,
                                                uint64_t globals_scan,
                                                uint64_t live_u64,
                                                uint64_t scan_u64,
                                                int64_t work,
                                                double *out_work_per_byte,
                                                double *out_bytes_per_work) {
    if (gc_percent < 0) {
        gc_percent = 100000;
    }

    int64_t heap_goal = hgc_pacer_u64_to_i64_sat(heap_goal_u64);
    int64_t scan_work_expected = hgc_pacer_u64_to_i64_sat(scan_work_expected_u64);
    int64_t max_scan_work = hgc_pacer_u64_to_i64_sat(scan_u64 + max_stack_scan + globals_scan);
    int64_t triggered_i64 = hgc_pacer_u64_to_i64_sat(triggered);
    int64_t live = hgc_pacer_u64_to_i64_sat(live_u64);

    if (work > scan_work_expected) {
        int64_t hard_goal =
            hgc_pacer_double_to_i64_sat((1.0 + (double)gc_percent / 100.0) * (double)heap_goal);
        int64_t ext_heap_goal;
        if (scan_work_expected > 0) {
            double ext_f =
                ((double)(heap_goal - triggered_i64) / (double)scan_work_expected) *
                    (double)max_scan_work +
                (double)triggered_i64;
            ext_heap_goal = hgc_pacer_double_to_i64_sat(ext_f);
        } else {
            ext_heap_goal = (heap_goal > triggered_i64) ? hard_goal : heap_goal;
        }
        scan_work_expected = max_scan_work;
        if (ext_heap_goal > hard_goal) {
            ext_heap_goal = hard_goal;
        }
        heap_goal = ext_heap_goal;
    }

    if (live > heap_goal) {
        heap_goal = hgc_pacer_double_to_i64_sat((double)heap_goal * HGC_PACER_MAX_OVERSHOOT);
        scan_work_expected = max_scan_work;
    }

    int64_t scan_work_remaining = scan_work_expected - work;
    if (scan_work_remaining < HGC_PACER_MIN_SCAN_WORK_REMAINING) {
        scan_work_remaining = HGC_PACER_MIN_SCAN_WORK_REMAINING;
    }

    int64_t heap_remaining = heap_goal - live;
    if (heap_remaining <= 0) {
        heap_remaining = 1;
    }

    double work_per_byte = (double)scan_work_remaining / (double)heap_remaining;
    double bytes_per_work = (double)heap_remaining / (double)scan_work_remaining;
    if (out_work_per_byte) *out_work_per_byte = work_per_byte;
    if (out_bytes_per_work) *out_bytes_per_work = bytes_per_work;
}

/* Go: gcControllerState.revise */
static inline void hgc_pacer_revise(HGCPacer *p) {
    uint64_t heap_goal = hgc_pacer_heap_goal(p);
    uint64_t scan_work_expected = p->last_heap_scan + p->last_stack_scan + p->globals_scan;
    int64_t work = p->heap_scan_work + p->stack_scan_work + p->globals_scan_work;
    hgc_pacer_revise_from_values(p->gc_percent,
                                 p->triggered,
                                 heap_goal,
                                 scan_work_expected,
                                 p->max_stack_scan,
                                 p->globals_scan,
                                 p->heap_live,
                                 p->heap_scan,
                                 work,
                                 &p->assist_work_per_byte,
                                 &p->assist_bytes_per_work);
}

/* Go: gcControllerState.startCycle */
static inline void hgc_pacer_start_cycle(HGCPacer *p, int64_t mark_start_ns, int procs) {
    p->heap_scan_work = 0;
    p->stack_scan_work = 0;
    p->globals_scan_work = 0;
    p->assist_time_ns = 0;
    p->idle_mark_time_ns = 0;
    p->mark_start_ns = mark_start_ns;
    p->triggered = p->heap_live;

    if (procs > 0) {
        double total_util_goal = (double)procs * HGC_PACER_BG_UTILIZATION;
        int64_t dedicated = (int64_t)(total_util_goal + 0.5);
        double util_error = (double)dedicated / total_util_goal - 1.0;
        if (util_error < -HGC_PACER_MAX_UTIL_ERROR || util_error > HGC_PACER_MAX_UTIL_ERROR) {
            if ((double)dedicated > total_util_goal) {
                dedicated--;
            }
            p->fractional_utilization_goal =
                (total_util_goal - (double)dedicated) / (double)procs;
        } else {
            p->fractional_utilization_goal = 0.0;
        }
        p->dedicated_mark_workers = dedicated;
    } else {
        p->dedicated_mark_workers = 0;
        p->fractional_utilization_goal = 0.0;
    }

    hgc_pacer_revise(p);
}

/* Go: gcControllerState.endCycle */
static inline void hgc_pacer_end_cycle(HGCPacer *p, int64_t now_ns, int procs) {
    p->last_heap_goal = hgc_pacer_heap_goal(p);

    int64_t assist_duration = now_ns - p->mark_start_ns;
    double utilization = HGC_PACER_BG_UTILIZATION;
    if (assist_duration > 0 && procs > 0) {
        utilization +=
            (double)p->assist_time_ns / ((double)assist_duration * (double)procs);
    }

    if (p->heap_live <= p->triggered) {
        return;
    }

    double idle_utilization = 0.0;
    if (assist_duration > 0 && procs > 0) {
        idle_utilization =
            (double)p->idle_mark_time_ns / ((double)assist_duration * (double)procs);
    }

    int64_t scan_work = p->heap_scan_work + p->stack_scan_work + p->globals_scan_work;
    if (scan_work <= 0) {
        return;
    }

    /* Guard against 1:1 thread oversubscription pushing utilization >= 1.0. */
    if (utilization >= 0.999) {
        utilization = 0.999;
    }

    double current_cons_mark =
        ((double)(p->heap_live - p->triggered) * (utilization + idle_utilization)) /
        ((double)scan_work * (1.0 - utilization));
    if (!isfinite(current_cons_mark) || current_cons_mark < 0.0) {
        return;
    }

    p->cons_mark = current_cons_mark;
    for (int i = 0; i < 4; i++) {
        if (p->last_cons_mark[i] > p->cons_mark) {
            p->cons_mark = p->last_cons_mark[i];
        }
    }
    p->last_cons_mark[0] = p->last_cons_mark[1];
    p->last_cons_mark[1] = p->last_cons_mark[2];
    p->last_cons_mark[2] = p->last_cons_mark[3];
    p->last_cons_mark[3] = current_cons_mark;
}

/* Go: gcControllerState.resetLive */
static inline void hgc_pacer_reset_live(HGCPacer *p, uint64_t bytes_marked) {
    p->heap_marked = bytes_marked;
    p->heap_live = bytes_marked;
    uint64_t heap_work = (p->heap_scan_work > 0) ? (uint64_t)p->heap_scan_work : 0ULL;
    uint64_t stack_work = (p->stack_scan_work > 0) ? (uint64_t)p->stack_scan_work : 0ULL;
    p->heap_scan = heap_work;
    p->last_heap_scan = heap_work;
    p->last_stack_scan = stack_work;
    p->triggered = HGC_PACER_NO_TRIGGER;
}

/* Go: gcControllerState.init */
static inline void hgc_pacer_init(HGCPacer *p,
                                  int32_t gc_percent,
                                  int64_t memory_limit,
                                  uint64_t default_heap_minimum) {
    memset(p, 0, sizeof(*p));
    p->default_heap_minimum =
        default_heap_minimum ? default_heap_minimum : HGC_PACER_DEFAULT_HEAP_MINIMUM;
    p->heap_minimum = p->default_heap_minimum;
    p->triggered = HGC_PACER_NO_TRIGGER;
    p->memory_limit = INT64_MAX;
    hgc_pacer_set_gc_percent(p, gc_percent);
    hgc_pacer_set_memory_limit(p, memory_limit);
    hgc_pacer_commit(p, true);
}

#ifdef __cplusplus
}
#endif

#endif /* LLGO_HYBRIDGC_PACER_H */
